package scene

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-zeromq/zmq4"

	"growcast/internal/camera"
	"growcast/internal/ffmpeg"
	"growcast/internal/overlay"
	"growcast/internal/types"
)

// Orchestrator manages scene composition and switching via a single persistent FFmpeg
// process. Scene switching is performed by sending ZMQ commands to FFmpeg's
// streamselect filter — no process restart, no RTMP reconnect to the output.
type Orchestrator struct {
	scenes          map[string]*types.Scene
	cameras         map[string]*types.Camera
	outputs         map[string]*types.Output
	encoding        types.EncodingConfig
	hwAccel         types.HWAccelConfig
	sceneSwitch     *types.SceneSwitchConfig
	audioSource     *types.AudioSource
	overlayRenderer *overlay.Renderer
	ffmpegExec      *ffmpeg.Executor
	cameraManager   *camera.Manager

	currentScene   string
	currentProcess *ffmpeg.Process
	sceneIndexMap  map[string]int // sceneID → streamselect index
	orderedScenes  []string       // scene IDs in filter order (assigned at Start)

	mu       sync.RWMutex
	stopCh   chan struct{}
	statusCh chan SceneStatus
}

// SceneStatus represents the status of a scene transition.
type SceneStatus struct {
	Scene    string
	Status   string // "started", "error", "stopped"
	Error    error
	Duration time.Duration
}

// NewOrchestrator creates a new scene orchestrator.
func NewOrchestrator(
	scenes map[string]*types.Scene,
	cameras map[string]*types.Camera,
	outputs map[string]*types.Output,
	encoding types.EncodingConfig,
	hwAccel types.HWAccelConfig,
	sceneSwitch *types.SceneSwitchConfig,
	ffmpegExec *ffmpeg.Executor,
	overlayRenderer *overlay.Renderer,
	audioSource *types.AudioSource,
	cameraManager *camera.Manager,
) *Orchestrator {
	return &Orchestrator{
		scenes:          scenes,
		cameras:         cameras,
		outputs:         outputs,
		encoding:        encoding,
		hwAccel:         hwAccel,
		sceneSwitch:     sceneSwitch,
		audioSource:     audioSource,
		ffmpegExec:      ffmpegExec,
		overlayRenderer: overlayRenderer,
		cameraManager:   cameraManager,
		stopCh:          make(chan struct{}),
		statusCh:        make(chan SceneStatus, 10),
	}
}

// Start builds the unified FFmpeg command and starts the single persistent process.
func (o *Orchestrator) Start(ctx context.Context) error {
	// Assign scene indices deterministically.
	o.orderedScenes = o.determineSceneOrder()
	o.sceneIndexMap = make(map[string]int, len(o.orderedScenes))
	for i, id := range o.orderedScenes {
		o.sceneIndexMap[id] = i
	}

	defaultScene := o.sceneSwitch.DefaultScene
	if defaultScene == "" && len(o.orderedScenes) > 0 {
		defaultScene = o.orderedScenes[0]
	}
	if defaultScene == "" {
		return fmt.Errorf("no default scene configured")
	}

	defaultIdx, ok := o.sceneIndexMap[defaultScene]
	if !ok {
		return fmt.Errorf("default scene not found in index: %s", defaultScene)
	}

	cmd, err := o.buildUnifiedCommand(ctx, defaultIdx)
	if err != nil {
		return fmt.Errorf("failed to build unified FFmpeg command: %w", err)
	}

	fmt.Println("Starting unified FFmpeg process...")
	proc, err := o.ffmpegExec.RunCommand(ctx, cmd...)
	if err != nil {
		return fmt.Errorf("failed to start FFmpeg: %w", err)
	}

	o.mu.Lock()
	o.currentScene = defaultScene
	o.currentProcess = proc
	o.mu.Unlock()

	select {
	case o.statusCh <- SceneStatus{Scene: defaultScene, Status: "started"}:
	default:
	}

	go o.monitorProcess(ctx, proc)

	if o.sceneSwitch.Enabled && len(o.sceneSwitch.SceneOrder) > 0 {
		go o.runSceneSwitcher(ctx)
	}

	return nil
}

// StartScene switches to the specified scene by sending a ZMQ command to FFmpeg's
// streamselect filter. No process restart occurs — the RTMP connection to the output
// remains uninterrupted.
func (o *Orchestrator) StartScene(ctx context.Context, sceneID string) error {
	o.mu.RLock()
	_, exists := o.scenes[sceneID]
	idx, ok := o.sceneIndexMap[sceneID]
	o.mu.RUnlock()

	if !exists {
		return fmt.Errorf("scene not found: %s", sceneID)
	}
	if !ok {
		return fmt.Errorf("scene not in filter index: %s", sceneID)
	}

	// Send ZMQ command outside the lock — this is a network operation and must not
	// hold the mutex, otherwise a hung ZMQ recv (e.g. FFmpeg dead) deadlocks the
	// entire orchestrator including the restart logic in monitorProcess.
	zmqCmd := fmt.Sprintf("streamselect@sel map %d", idx)
	if err := sendZMQCommand(ctx, o.sceneSwitch.ZMQAddress, zmqCmd); err != nil {
		return fmt.Errorf("ZMQ scene switch failed: %w", err)
	}

	o.mu.Lock()
	o.currentScene = sceneID
	o.mu.Unlock()

	select {
	case o.statusCh <- SceneStatus{Scene: sceneID, Status: "started"}:
	default:
	}

	fmt.Printf("Scene switched to: %s\n", sceneID)
	return nil
}

// GetCurrentScene returns the currently active scene ID.
func (o *Orchestrator) GetCurrentScene() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.currentScene
}

// StatusChannel returns the channel that receives scene status updates.
func (o *Orchestrator) StatusChannel() <-chan SceneStatus {
	return o.statusCh
}

// Stop stops the orchestrator and the single FFmpeg process.
func (o *Orchestrator) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	close(o.stopCh)

	if o.currentProcess != nil {
		return o.currentProcess.Stop()
	}

	return nil
}

// monitorProcess watches the FFmpeg process stderr and exit status.
// It also detects stalls: if FFmpeg stops writing to stderr for staleTimeout,
// its filtergraph has almost certainly blocked on a stalled RTMP/RTMPS write,
// and we force-kill it so the restart logic can recover the stream.
func (o *Orchestrator) monitorProcess(ctx context.Context, proc *ffmpeg.Process) {
	startTime := time.Now()

	// Track when we last received any stderr output. FFmpeg writes progress
	// stats every ~500ms while encoding; silence means the filtergraph is stuck.
	var lastMu sync.Mutex
	lastOutput := time.Now()

	// Ring buffer holds the last crashBufSize lines (including frame= progress
	// lines) so we can dump them on a crash exit for post-mortem diagnosis.
	const crashBufSize = 50
	crashBuf := make([]string, crashBufSize)
	var crashBufPos int
	var crashBufFull bool
	var crashBufMu sync.Mutex

	// Track the frame counter from FFmpeg progress lines. If the frame count
	// stops advancing while FFmpeg is still printing stats, it means the
	// filtergraph is blocked (e.g. a camera died and its input goroutine is
	// stuck waiting for the next packet). This is invisible to the silence-based
	// detector because FFmpeg still writes progress lines — it's just not
	// encoding new frames.
	var lastFrameMu sync.Mutex
	var lastFrameCount int64
	lastFrameChange := time.Now() // initialised to now so startup grace applies

	// Drain stderr in a goroutine so we can run the stall-detection ticker
	// concurrently. Log everything except the high-frequency progress lines
	// ("frame= 1234 fps=30.0 ...") — we want to see all connection events,
	// codec messages, and errors without drowning in stats noise.
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		for line := range proc.StderrChan {
			lastMu.Lock()
			lastOutput = time.Now()
			lastMu.Unlock()

			crashBufMu.Lock()
			crashBuf[crashBufPos] = line
			crashBufPos = (crashBufPos + 1) % crashBufSize
			if crashBufPos == 0 {
				crashBufFull = true
			}
			crashBufMu.Unlock()

			if strings.Contains(line, "frame=") {
				if n := parseFrameCount(line); n > 0 {
					lastFrameMu.Lock()
					if n != lastFrameCount {
						lastFrameCount = n
						lastFrameChange = time.Now()
					}
					lastFrameMu.Unlock()
				}
			} else {
				fmt.Printf("[FFmpeg +%.0fs] %s\n", time.Since(startTime).Seconds(), line)
			}
		}
	}()

	// Stall detection constants. Give FFmpeg time to start up before we start
	// checking; after that, 20s of silence almost certainly means it's stuck.
	// This timeout accommodates transient network hiccups and RTMP server delays.
	// Requires FFmpeg 4.4+ for reliable tee muxer output handling.
	const (
		startupGrace       = 20 * time.Second
		staleTimeout       = 20 * time.Second
		frozenFrameTimeout = 15 * time.Second // max time with no new frames while stats still flowing
		checkInterval      = 3 * time.Second
	)
	staleCheck := time.NewTicker(checkInterval)
	defer staleCheck.Stop()

waitLoop:
	for {
		select {
		case <-stderrDone:
			// Process exited on its own.
			break waitLoop
		case <-staleCheck.C:
			if time.Since(startTime) < startupGrace {
				continue
			}
			lastMu.Lock()
			silent := time.Since(lastOutput)
			lastMu.Unlock()
			if silent > staleTimeout {
				fmt.Printf("FFmpeg silent for %.0fs — stall detected (likely blocked RTMP write), force-killing...\n", silent.Seconds())
				proc.ForceStop()
				<-stderrDone
				break waitLoop
			}
			// Frozen-frame check: if FFmpeg is still printing progress but the
			// frame counter hasn't advanced, the filtergraph is blocked on a dead
			// camera input. The silence detector won't catch this because stderr
			// is still active. Detect it here and force-kill for fast recovery.
			lastFrameMu.Lock()
			frozenFor := time.Since(lastFrameChange)
			frozenCount := lastFrameCount
			lastFrameMu.Unlock()
			if frozenCount > 0 && frozenFor > frozenFrameTimeout {
				fmt.Printf("FFmpeg frame count frozen at %d for %.0fs — camera input stalled, force-killing...\n", frozenCount, frozenFor.Seconds())
				proc.ForceStop()
				<-stderrDone
				break waitLoop
			}
		case <-o.stopCh:
			return
		case <-ctx.Done():
			return
		}
	}

	err := <-proc.DoneChan

	o.mu.RLock()
	isCurrent := o.currentProcess == proc
	currentScene := o.currentScene
	o.mu.RUnlock()

	if !isCurrent {
		return
	}

	select {
	case o.statusCh <- SceneStatus{Scene: currentScene, Status: "error", Error: err}:
	default:
	}

	select {
	case <-o.stopCh:
		return
	case <-ctx.Done():
		return
	default:
	}

	uptime := time.Since(startTime)
	if err != nil {
		fmt.Printf("FFmpeg exited after %.0fs: %v\n", uptime.Seconds(), err)
		// On a signal exit (SIGBUS, SIGSEGV, etc.) dump the last stderr lines so
		// we have crash context without needing a separate log file.
		if strings.Contains(err.Error(), "signal:") {
			crashBufMu.Lock()
			start := crashBufPos
			full := crashBufFull
			localBuf := make([]string, crashBufSize)
			copy(localBuf, crashBuf)
			crashBufMu.Unlock()

			fmt.Println("=== FFmpeg crash context (last stderr lines) ===")
			count := crashBufSize
			if !full {
				count = start
				start = 0
			}
			for i := 0; i < count; i++ {
				if line := localBuf[(start+i)%crashBufSize]; line != "" {
					fmt.Printf("  crash> %s\n", line)
				}
			}
			fmt.Println("=== end crash context ===")
		}
	} else {
		fmt.Printf("FFmpeg exited after %.0fs\n", uptime.Seconds())
	}

	// If the process died very quickly it's probably a config/startup error;
	// delay the restart to avoid a tight crash loop. Otherwise restart
	// immediately to minimise stream downtime.
	if uptime < 10*time.Second {
		fmt.Println("Process was short-lived; waiting 5s before restart to avoid crash loop...")
		select {
		case <-time.After(5 * time.Second):
		case <-o.stopCh:
			return
		case <-ctx.Done():
			return
		}
	}

	// Rebuild command starting from the current scene.
	o.mu.RLock()
	sceneToRestore := o.currentScene
	o.mu.RUnlock()

	startIdx := 0
	if idx, ok := o.sceneIndexMap[sceneToRestore]; ok {
		startIdx = idx
	}

	cmd, buildErr := o.buildUnifiedCommand(ctx, startIdx)
	if buildErr != nil {
		fmt.Printf("Failed to build restart command: %v\n", buildErr)
		return
	}

	fmt.Printf("Restarting FFmpeg with scene: %s\n", sceneToRestore)
	newProc, startErr := o.ffmpegExec.RunCommand(ctx, cmd...)
	if startErr != nil {
		fmt.Printf("Failed to restart FFmpeg: %v\n", startErr)
		return
	}

	fmt.Println("FFmpeg restarted")

	o.mu.Lock()
	o.currentProcess = newProc
	o.mu.Unlock()

	select {
	case o.statusCh <- SceneStatus{Scene: sceneToRestore, Status: "started"}:
	default:
	}

	go o.monitorProcess(ctx, newProc)
}

// runSceneSwitcher cycles through the configured scene order on a timer.
// If ZMQ commands fail repeatedly it forcibly kills the FFmpeg process so that
// monitorProcess can restart it — this handles the case where FFmpeg is alive
// but stuck (e.g. its filtergraph is blocked on a stalled RTMP output).
func (o *Orchestrator) runSceneSwitcher(ctx context.Context) {
	if len(o.sceneSwitch.SceneOrder) == 0 {
		return
	}

	ticker := time.NewTicker(o.sceneSwitch.Interval)
	defer ticker.Stop()

	sceneIndex := 0
	consecutiveFailures := 0
	const maxConsecutiveFailures = 3

	for {
		select {
		case <-ctx.Done():
			return
		case <-o.stopCh:
			return
		case <-ticker.C:
			nextScene := o.sceneSwitch.SceneOrder[sceneIndex]
			if err := o.StartScene(ctx, nextScene); err != nil {
				consecutiveFailures++
				fmt.Printf("Error switching to scene %s: %v (%d/%d consecutive failures)\n",
					nextScene, err, consecutiveFailures, maxConsecutiveFailures)
				if consecutiveFailures >= maxConsecutiveFailures {
					fmt.Println("Too many consecutive ZMQ failures — FFmpeg appears stuck; forcing restart...")
					o.killCurrentProcess()
					consecutiveFailures = 0
				}
			} else {
				consecutiveFailures = 0
			}
			sceneIndex = (sceneIndex + 1) % len(o.sceneSwitch.SceneOrder)
		}
	}
}

// killCurrentProcess force-kills the current FFmpeg process without a graceful
// wait. Used when FFmpeg is confirmed stuck (ZMQ unresponsive); sending 'q' to
// stdin won't help because the main thread is blocked on the stalled output.
// monitorProcess detects the exit and restarts automatically.
func (o *Orchestrator) killCurrentProcess() {
	o.mu.RLock()
	proc := o.currentProcess
	o.mu.RUnlock()
	if proc != nil {
		fmt.Println("Force-killing stuck FFmpeg process...")
		proc.ForceStop()
		fmt.Println("FFmpeg process killed.")
	}
}

// determineSceneOrder returns a deterministic ordered list of all scene IDs.
// SceneOrder entries come first (in config order), remaining scenes appended sorted.
func (o *Orchestrator) determineSceneOrder() []string {
	ordered := make([]string, 0, len(o.scenes))
	seen := make(map[string]bool, len(o.scenes))

	for _, id := range o.sceneSwitch.SceneOrder {
		if _, exists := o.scenes[id]; exists {
			ordered = append(ordered, id)
			seen[id] = true
		}
	}

	var extras []string
	for id := range o.scenes {
		if !seen[id] {
			extras = append(extras, id)
		}
	}
	sort.Strings(extras)
	return append(ordered, extras...)
}

// collectAllCameras returns a sorted list of unique camera IDs used across all scenes.
func (o *Orchestrator) collectAllCameras() []string {
	seen := make(map[string]bool)
	for _, sceneID := range o.orderedScenes {
		for _, camID := range o.scenes[sceneID].Cameras {
			seen[camID] = true
		}
	}
	result := make([]string, 0, len(seen))
	for camID := range seen {
		result = append(result, camID)
	}
	sort.Strings(result)
	return result
}

// buildUnifiedCommand constructs the single FFmpeg command containing all scene layouts
// in one filter_complex with streamselect for ZMQ-driven runtime scene switching.
// initialSceneIdx is the streamselect map= value to use at startup (0-based).
func (o *Orchestrator) buildUnifiedCommand(ctx context.Context, initialSceneIdx int) ([]string, error) {
	if len(o.orderedScenes) == 0 {
		return nil, fmt.Errorf("no scenes configured")
	}

	allCamIDs := o.collectAllCameras()

	// Count how many scenes each camera appears in.
	camUsage := make(map[string]int, len(allCamIDs))
	for _, sceneID := range o.orderedScenes {
		for _, camID := range o.scenes[sceneID].Cameras {
			camUsage[camID]++
		}
	}

	builder := ffmpeg.NewCommandBuilder()

	// When both NVENC encode AND CUVID decode are active, FFmpeg sees two CUDA
	// contexts and may pick a different device for the filter graph than the
	// encoder uses (e.g. cuda1 for filters vs cuda0 for the encoder). That
	// cross-device frame upload causes misaligned memory and a SIGBUS crash.
	// Pinning the filter device fixes this. We only do it when decode=true
	// because with decode=false there is only one CUDA context (the encoder's)
	// and -filter_hw_device requires a pre-initialised device to reference.
	if o.hwAccel.Enabled && o.hwAccel.Decode {
		builder.RawArgs("-filter_hw_device", fmt.Sprintf("cuda:%s", o.hwAccel.Device))
	}

	// Input 0: audio source (external stream or silent audio if not configured).
	if o.audioSource != nil && o.audioSource.Enabled && o.audioSource.URL != "" {
		// External audio source (e.g., Azuracast radio stream)
		sampleRate := o.audioSource.SampleRate
		if sampleRate == 0 {
			sampleRate = 44100
		}
		channels := o.audioSource.Channels
		if channels == 0 {
			channels = 2
		}

		audioInputArgs := []string{}
		if o.audioSource.Reconnect {
			reconnectDelay := o.audioSource.ReconnectDelay
			if reconnectDelay == 0 {
				reconnectDelay = 1
			}
			audioInputArgs = append(audioInputArgs,
				"-reconnect", "1",
				"-reconnect_streamed", "1",
				"-reconnect_delay_max", fmt.Sprintf("%d", reconnectDelay),
			)
		}

		if o.audioSource.Format != "" {
			audioInputArgs = append(audioInputArgs, "-f", o.audioSource.Format)
		}

		// Increase thread queue to prevent "Thread message queue blocking" warnings
		// and ensure audio frames don't cause filtergraph stalls (observed in crash logs).
		audioInputArgs = append(audioInputArgs, "-thread_queue_size", "512")
		audioInputArgs = append(audioInputArgs, "-i", o.audioSource.URL)
		builder.RawArgs(audioInputArgs...)
	} else {
		// Silent audio source (cameras have no audio)
		builder.RawArgs("-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=44100")
	}

	// Inputs 1..N: one RTSP input per unique camera (sorted for determinism).
	camInputIdx := make(map[string]int, len(allCamIDs))
	for i, camID := range allCamIDs {
		url, err := o.cameraManager.GetRTSPSURL(camID)
		if err != nil {
			return nil, fmt.Errorf("camera %s: %w", camID, err)
		}
		// When hardware decoding is enabled, instruct FFmpeg to decode on the GPU
		// using h264_cuvid. Frames come out in CUDA format and are later downloaded
		// to system memory by hwdownload steps added to the filter_complex.
		var hwDecodeOpts []string
		if o.hwAccel.Enabled && o.hwAccel.Decode {
			hwDecodeOpts = []string{
				"-hwaccel", "cuda",
				"-hwaccel_device", o.hwAccel.Device,
				"-hwaccel_output_format", "cuda",
				"-c:v", "h264_cuvid",
			}
		}

		inputOpts := append(hwDecodeOpts,
			"-thread_queue_size", "512",
			"-rtsp_transport", "tcp",
			"-rtsp_flags", "prefer_tcp",
		)
		builder.InputWithOptions(url, inputOpts...)
		camInputIdx[camID] = i + 1
	}

	// Build filter_complex parts.
	var parts []string

	// Step 0 (HW decode path only): download each camera's CUDA-decoded frame back to
	// system memory so that all downstream software filters (scale, hstack, zmq, etc.)
	// receive ordinary yuv420p frames. Each camera gets a unique [cam_dl_ID] pad.
	//
	// NVDEC (h264_cuvid) produces NV12 surfaces in CUDA memory. hwdownload cannot
	// convert directly to yuv420p — it can only output the native CUDA pixel format
	// (nv12). The subsequent `format=yuv420p` is a software format conversion that
	// all downstream filters (scale, hstack, drawtext, hwupload_cuda) accept.
	if o.hwAccel.Enabled && o.hwAccel.Decode {
		for _, camID := range allCamIDs {
			idx := camInputIdx[camID]
			dlLabel := fmt.Sprintf("[cam_dl_%s]", sanitizeLabel(camID))
			parts = append(parts, fmt.Sprintf("[%d:v]hwdownload,format=nv12,format=yuv420p%s", idx, dlLabel))
		}
	}

	// camSourcePad returns the filter pad that carries the raw decoded frame for a
	// given camera, taking into account whether HW decode is active.
	camSourcePad := func(camID string) string {
		if o.hwAccel.Enabled && o.hwAccel.Decode {
			return fmt.Sprintf("[cam_dl_%s]", sanitizeLabel(camID))
		}
		return fmt.Sprintf("[%d:v]", camInputIdx[camID])
	}

	// Step 1: split filters for cameras appearing in more than one scene.
	for _, camID := range allCamIDs {
		count := camUsage[camID]
		if count <= 1 {
			continue
		}
		pads := make([]string, count)
		for j := 0; j < count; j++ {
			pads[j] = fmt.Sprintf("[cam_%s_%d]", sanitizeLabel(camID), j)
		}
		parts = append(parts, fmt.Sprintf("%ssplit=%d%s", camSourcePad(camID), count, strings.Join(pads, "")))
	}

	// Step 2: pre-compute the camera pad label each scene will consume.
	camSplitAlloc := make(map[string]int, len(allCamIDs))
	sceneCamPads := make([][]string, len(o.orderedScenes))
	for sceneIdx, sceneID := range o.orderedScenes {
		scene := o.scenes[sceneID]
		pads := make([]string, len(scene.Cameras))
		for j, camID := range scene.Cameras {
			if camUsage[camID] > 1 {
				pads[j] = fmt.Sprintf("[cam_%s_%d]", sanitizeLabel(camID), camSplitAlloc[camID])
				camSplitAlloc[camID]++
			} else {
				pads[j] = camSourcePad(camID)
			}
		}
		sceneCamPads[sceneIdx] = pads
	}

	// Step 3: per-scene layout subgraphs; each produces [sceneN_v].
	const outputW, outputH = 1920, 1080
	for sceneIdx, sceneID := range o.orderedScenes {
		scene := o.scenes[sceneID]
		sceneFilters := buildSceneFilters(scene, sceneCamPads[sceneIdx], sceneIdx, outputW, outputH)
		parts = append(parts, sceneFilters...)
	}

	// Step 4: streamselect routes between all scene outputs.
	numScenes := len(o.orderedScenes)
	scenePads := make([]string, numScenes)
	for i := range o.orderedScenes {
		scenePads[i] = fmt.Sprintf("[scene%d_v]", i)
	}
	parts = append(parts, fmt.Sprintf(
		"%sstreamselect@sel=inputs=%d:map=%d[v_sel]",
		strings.Join(scenePads, ""), numScenes, initialSceneIdx,
	))

	// Step 5: zmq passthrough + fps normalisation + overlay.
	// Note: bind_address causes parsing issues on Windows, so we omit it and let
	// FFmpeg bind to the default ZMQ socket, then connect to it externally.
	//
	// fps=30 enforces a constant 30 fps at the filter-graph level. This is
	// necessary because -vsync passthrough (used on both encode paths) is
	// incompatible with the encoder-level -r flag; moving the frame-rate
	// constraint into the graph avoids that contradiction while still producing
	// a clean, constant-rate stream.  It also absorbs any timestamp jitter from
	// streamselect at scene-switch boundaries, preventing the drop≈frame
	// (duplicate-presentation) artefact seen with the default vsync mode.
	//
	// hwupload_cuda is intentionally NOT used here, even when NVENC is the encoder.
	// h264_nvenc accepts yuv420p (CPU) frames directly and handles the CPU→GPU
	// upload internally in the encoder thread. Running hwupload_cuda as a filter
	// caused SIGBUS on the Quadro P2000 (driver 535): the filter runs in a separate
	// thread from the encoder, and concurrent CUDA memory operations between the
	// filter thread and the NVENC encode thread produced misaligned memory accesses.
	// Letting the encoder own the CPU→GPU transfer avoids this race entirely.
	zmqChain := "[v_sel]zmq,fps=30"
	if o.overlayRenderer != nil {
		if overlayFilter := o.overlayRenderer.GetFFmpegFilter(outputW, outputH); overlayFilter != "" {
			zmqChain += "," + overlayFilter
		}
	}
	zmqChain += "[v]"
	parts = append(parts, zmqChain)

	// Step 6: audio processing — apply volume control if configured.
	audioChain := ""
	if o.audioSource != nil && o.audioSource.Enabled && o.audioSource.Volume > 0 && o.audioSource.Volume != 1.0 {
		// Apply volume filter to audio input 0
		audioChain = fmt.Sprintf("[0:a]volume=%.2f[a]", o.audioSource.Volume)
		parts = append(parts, audioChain)
	}

	filterComplex := strings.Join(parts, ";")
	builder.FilterComplex(filterComplex)

	// Map video and audio
	builder.RawArgs("-map", "[v]")
	if audioChain != "" {
		// Use the filtered audio
		builder.RawArgs("-map", "[a]")
	} else {
		// Use the raw audio from input 0
		builder.RawArgs("-map", "0:a?")
	}

	// Codec settings from the top-level encoding config (decoupled from outputs).
	preset := o.encoding.Preset
	if preset == "" {
		preset = "veryfast"
	}
	bitrate := o.encoding.Bitrate
	if bitrate == "" {
		bitrate = "5000k"
	}
	keyframeSeconds := o.encoding.KeyframeSeconds
	x264Params := o.encoding.X264Params

	if o.hwAccel.Enabled && o.hwAccel.Type == "nvenc" {
		// NVENC encode path.
		// Frames arrive as yuv420p (CPU) from the software filter chain. h264_nvenc
		// accepts yuv420p directly and handles the CPU→GPU upload internally, so no
		// hwupload_cuda filter is needed (and using one caused SIGBUS, see Step 5).
		// x264-params are silently skipped (NVENC uses a different parameter API).
		nvencPreset := mapNVENCPreset(preset)
		builder.VideoCodec("h264_nvenc").Preset(nvencPreset).Bitrate(bitrate)
		builder.RawArgs("-pix_fmt", "yuv420p")
		// Do NOT use -rc:v cbr. CBR accumulates rate-control state based on
		// output timestamps. Scene switches from streamselect introduce timestamp
		// discontinuities; after enough switches the CBR controller overshoots
		// q-max (observed q=40 against a q=2-31 cap) and the NVENC driver
		// dereferences an invalid quantisation table entry → SIGBUS. VBR (default)
		// uses soft bitrate targets and doesn't accumulate this broken state.
		//
		// -vsync passthrough: trust the timestamps produced by the filter graph
		// (streamselect already ensures monotonic output). Without this, FFmpeg's
		// default vsync mode tries to resync timestamps and presents duplicate
		// frames to the muxer; those extras are counted as "dropped" (drop≈frame
		// in progress output) and inflate the load on NVENC's rate controller.
		builder.RawArgs("-vsync", "passthrough")
		// max_muxing_queue_size: NVENC can encode faster than the muxer flushes.
		builder.RawArgs("-max_muxing_queue_size", "1024")
		builder.RawArgs("-c:a", "aac", "-b:a", "128k", "-ar", "44100", "-ac", "2")
		if keyframeSeconds > 0 {
			gopSize := keyframeSeconds * 30
			builder.RawArgs("-g", fmt.Sprintf("%d", gopSize))
		}
		if x264Params != "" {
			fmt.Printf("[hwaccel] Warning: encoding.x264_params (%q) is not supported with NVENC and will be ignored\n", x264Params)
		}
	} else {
		// Software (x264) encode path.
		builder.VideoCodec("h264").Preset(preset).Bitrate(bitrate)
		builder.RawArgs("-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "128k", "-ar", "44100", "-ac", "2")
		// -vsync passthrough: trust the timestamps produced by the filter graph.
		// Without this, FFmpeg's default vsync mode tries to resync timestamps
		// and presents duplicate frames to the muxer (observed as drop≈frame in
		// progress output). Those extras stress x264's rate controller and can
		// cause it to produce q values beyond its own configured range, leading
		// to out-of-bounds table accesses and SIGBUS. The same fix was already
		// applied to the NVENC path for the same reason.
		builder.RawArgs("-vsync", "passthrough")
		builder.RawArgs("-max_muxing_queue_size", "1024")
		if keyframeSeconds > 0 {
			gopSize := keyframeSeconds * 30
			builder.RawArgs("-g", fmt.Sprintf("%d", gopSize))
		}
		if x264Params != "" {
			builder.RawArgs("-x264-params", x264Params)
		}
	}

	// Add RTMP connection reliability settings
	// These help prevent connection drops and improve stream stability
	builder.RawArgs(
		"-reconnect", "1", // Enable reconnect on connection loss
		"-reconnect_streamed", "1", // Reconnect for streamed protocols
		"-reconnect_delay_max", "5", // Max delay between reconnects (seconds)
		"-rtmp_buffer", "1000", // RTMP buffer size (milliseconds)
		"-flush_packets", "0", // Don't flush packets immediately (better for network)
	)

	// Output(s): single output uses -f flv; multiple outputs use the tee muxer to
	// encode once and write to N destinations.
	var enabledOutputs []*types.Output
	for _, out := range o.outputs {
		if out.Enabled {
			enabledOutputs = append(enabledOutputs, out)
		}
	}
	if len(enabledOutputs) == 0 {
		return nil, fmt.Errorf("no enabled outputs configured")
	}
	if len(enabledOutputs) == 1 {
		builder.RawArgs("-f", "flv", buildOutputURL(enabledOutputs[0]))
	} else {
		teeParts := make([]string, 0, len(enabledOutputs))
		for _, out := range enabledOutputs {
			teeParts = append(teeParts, fmt.Sprintf("[f=flv]%s", buildOutputURL(out)))
		}
		builder.RawArgs("-f", "tee", strings.Join(teeParts, "|"))
	}

	return builder.Build(), nil
}

// buildOutputURL constructs the full streaming URL for an output, appending the key.
func buildOutputURL(out *types.Output) string {
	url := out.URL
	if out.Key != "" && !strings.Contains(url, "?") && !strings.Contains(url, out.Key) {
		url = url + "/" + out.Key
	}
	return url
}

// buildSceneFilters returns the filter_complex chain parts that scale and compose the
// cameras for one scene, producing the output pad [sceneN_v].
// sceneIdx is used to generate unique intermediate pad labels across scenes.
func buildSceneFilters(scene *types.Scene, camPads []string, sceneIdx, w, h int) []string {
	switch len(scene.Cameras) {
	case 1:
		return []string{
			fmt.Sprintf("%sscale=%d:%d[scene%d_v]", camPads[0], w, h, sceneIdx),
		}
	case 2:
		cw := w / 2
		return []string{
			fmt.Sprintf("%sscale=%d:%d[sc%d_0]", camPads[0], cw, h, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_1]", camPads[1], cw, h, sceneIdx),
			fmt.Sprintf("[sc%d_0][sc%d_1]hstack=inputs=2[scene%d_v]", sceneIdx, sceneIdx, sceneIdx),
		}
	case 3:
		tw, th := w, h/2
		bw, bh := w/2, h/2
		return []string{
			fmt.Sprintf("%sscale=%d:%d[sc%d_0]", camPads[0], tw, th, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_1]", camPads[1], bw, bh, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_2]", camPads[2], bw, bh, sceneIdx),
			fmt.Sprintf("[sc%d_1][sc%d_2]hstack=inputs=2[sc%d_12]", sceneIdx, sceneIdx, sceneIdx),
			fmt.Sprintf("[sc%d_0][sc%d_12]vstack=inputs=2[scene%d_v]", sceneIdx, sceneIdx, sceneIdx),
		}
	case 4:
		cw, ch := w/2, h/2
		return []string{
			fmt.Sprintf("%sscale=%d:%d[sc%d_0]", camPads[0], cw, ch, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_1]", camPads[1], cw, ch, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_2]", camPads[2], cw, ch, sceneIdx),
			fmt.Sprintf("%sscale=%d:%d[sc%d_3]", camPads[3], cw, ch, sceneIdx),
			fmt.Sprintf("[sc%d_0][sc%d_1]hstack=inputs=2[sc%d_h0]", sceneIdx, sceneIdx, sceneIdx),
			fmt.Sprintf("[sc%d_2][sc%d_3]hstack=inputs=2[sc%d_h1]", sceneIdx, sceneIdx, sceneIdx),
			fmt.Sprintf("[sc%d_h0][sc%d_h1]vstack=inputs=2[scene%d_v]", sceneIdx, sceneIdx, sceneIdx),
		}
	default:
		// For more than 4 cameras, show the first camera only.
		return []string{
			fmt.Sprintf("%sscale=%d:%d[scene%d_v]", camPads[0], w, h, sceneIdx),
		}
	}
}

// parseFrameCount extracts the frame number from an FFmpeg progress line.
// Progress lines look like: "frame= 116998 fps= 29 q=33.0 size= ..."
// Returns 0 if the line can't be parsed.
func parseFrameCount(line string) int64 {
	// Find "frame=" and parse the integer that follows it.
	idx := strings.Index(line, "frame=")
	if idx < 0 {
		return 0
	}
	s := strings.TrimSpace(line[idx+len("frame="):])
	// The value ends at the first space or end-of-string.
	end := strings.IndexByte(s, ' ')
	if end >= 0 {
		s = s[:end]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// sanitizeLabel replaces characters that are invalid in FFmpeg filter pad labels.
func sanitizeLabel(s string) string {
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteRune(c)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}

// mapNVENCPreset converts an x264-style preset name to the equivalent NVENC
// performance preset (p1–p7). p1 is fastest/lowest quality; p7 is slowest/highest.
// If the string is already a valid NVENC preset (p1–p7 or a legacy name like "fast"),
// it is returned unchanged so users can specify NVENC presets directly.
func mapNVENCPreset(preset string) string {
	switch preset {
	case "ultrafast", "superfast":
		return "p1"
	case "veryfast":
		return "p2"
	case "faster":
		return "p3"
	case "fast":
		return "p4"
	case "medium", "":
		return "p4"
	case "slow":
		return "p6"
	case "slower", "veryslow":
		return "p7"
	default:
		// Pass through — user may have already specified a NVENC preset directly.
		return preset
	}
}

// sendZMQCommand sends a command to FFmpeg's zmq filter REP socket using a transient
// REQ connection. The entire operation runs in a goroutine and is bounded by a
// 5-second timeout. Running in a goroutine is intentional: zmq4's Close() can
// block after a failed Recv (e.g. when FFmpeg's filtergraph is stuck on a stalled
// RTMP write), which would trap the caller indefinitely if Close were called inline.
func sendZMQCommand(ctx context.Context, address, command string) error {
	type result struct{ err error }
	done := make(chan result, 1)

	cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	go func() {
		req := zmq4.NewReq(cmdCtx)
		defer req.Close()

		if err := req.Dial(address); err != nil {
			done <- result{fmt.Errorf("zmq dial %s: %w", address, err)}
			return
		}
		if err := req.Send(zmq4.NewMsg([]byte(command))); err != nil {
			done <- result{fmt.Errorf("zmq send: %w", err)}
			return
		}
		if _, err := req.Recv(); err != nil {
			done <- result{fmt.Errorf("zmq recv: %w", err)}
			return
		}
		done <- result{}
	}()

	select {
	case r := <-done:
		return r.err
	case <-cmdCtx.Done():
		return fmt.Errorf("zmq command timed out: %w", cmdCtx.Err())
	}
}
