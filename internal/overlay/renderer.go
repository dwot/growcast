package overlay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"growcast/internal/types"
	"growcast/internal/util"
)

// Renderer manages the stats, plant-ticker, and now-playing overlays.
//
// All overlays are driven by writing small text files that FFmpeg re-reads on
// each rendered frame via drawtext's textfile=<path>:reload=1 option. This
// lets overlay content update continuously without touching the running FFmpeg
// process.
//
// Each logical line of multi-line content (sensor stack, now-playing) is
// written to its own single-line file and rendered by a dedicated drawtext
// instance with a manually computed y-offset. This avoids relying on FFmpeg's
// multi-line text rendering, which behaves inconsistently across builds: some
// pre-built binaries (e.g. Alpine's FFmpeg package) render the newline byte in
// a textfile as a visible placeholder glyph instead of a line break.
type Renderer struct {
	config    *types.Overlay
	plantPath string // temp file read by FFmpeg for the plant-ticker drawtext

	// Per-line stats files — one per sensor, each containing a single line of
	// text so that separate drawtext instances can render them at fixed y offsets.
	statsTempPath string // "Temp: N.N°F ^/v/-"
	statsRHPath   string // "RH:   N.N%   ^/v/-"
	statsVPDPath  string // "VPD:  N.NN   ^/v/-"

	// Per-line now-playing files.
	npArtistPath string // artist name
	npTitlePath  string // track title

	mu         sync.Mutex
	plants     []isleyPlant
	plantIndex int

	stopOnce sync.Once
	stopCh   chan struct{}
}

// --- Isley API types --------------------------------------------------------

type isleyResponse struct {
	Plants  []isleyPlant                        `json:"plants"`
	Sensors map[string]map[string][]isleySensor `json:"sensors"`
}

type isleyPlant struct {
	Name          string              `json:"name"`
	BreederName   string              `json:"breeder_name"`
	CurrentDay    int                 `json:"current_day"`
	LinkedSensors []isleyLinkedSensor `json:"linked_sensors"`
}

type isleyLinkedSensor struct {
	Name   string  `json:"name"`
	Value  float64 `json:"value"`
	Unit   string  `json:"unit"`
	Trend  string  `json:"trend"`
	Source string  `json:"source"`
	Type   string  `json:"type"`
}

type isleySensor struct {
	ID    int     `json:"id"`
	Trend string  `json:"trend"` // "up", "down", "flat"
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}

// --- Azuracast NowPlaying API types -----------------------------------------

type azuraNowPlayingResponse struct {
	NowPlaying azuraNowPlayingEntry `json:"now_playing"`
}

type azuraNowPlayingEntry struct {
	Song azuraSong `json:"song"`
}

type azuraSong struct {
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

// ----------------------------------------------------------------------------

// NewRenderer creates a new overlay renderer.
func NewRenderer(config *types.Overlay) *Renderer {
	if config == nil {
		return nil
	}
	return &Renderer{
		config: config,
		stopCh: make(chan struct{}),
	}
}

// Start initialises temp files and launches background goroutines.
func (r *Renderer) Start() error {
	if r == nil {
		return nil
	}

	fmt.Printf("overlay: Start() — api_url=%q file_path=%q\n",
		util.RedactURL(r.config.StatsAPIURL), r.config.StatsFilePath)

	// Reserve temp file paths (files are created immediately so FFmpeg never
	// tries to open a non-existent path at startup).
	tmpDir := os.TempDir()
	r.plantPath = filepath.Join(tmpDir, "growcast_plants.txt")
	r.statsTempPath = filepath.Join(tmpDir, "growcast_stats_temp.txt")
	r.statsRHPath = filepath.Join(tmpDir, "growcast_stats_rh.txt")
	r.statsVPDPath = filepath.Join(tmpDir, "growcast_stats_vpd.txt")
	r.npArtistPath = filepath.Join(tmpDir, "growcast_np_artist.txt")
	r.npTitlePath = filepath.Join(tmpDir, "growcast_np_title.txt")

	fmt.Printf("overlay: temp files — plant=%s stats_temp=%s stats_rh=%s stats_vpd=%s np_artist=%s np_title=%s\n",
		r.plantPath, r.statsTempPath, r.statsRHPath, r.statsVPDPath, r.npArtistPath, r.npTitlePath)

	// Write placeholder content so the files exist before FFmpeg opens them.
	for _, p := range []string{
		r.plantPath,
		r.statsTempPath, r.statsRHPath, r.statsVPDPath,
		r.npArtistPath, r.npTitlePath,
	} {
		if err := os.WriteFile(p, []byte(" "), 0600); err != nil {
			fmt.Printf("overlay: warning — could not create temp file %s: %v\n", p, err)
		}
	}

	// Start the sensor/stats source.
	if r.config.StatsAPIURL != "" {
		fmt.Printf("overlay: starting API mode (interval=%s)\n", r.config.StatsAPIInterval)
		if err := r.startAPIMode(); err != nil {
			return err
		}
	} else if r.config.StatsFilePath != "" {
		fmt.Printf("overlay: starting file mode (path=%s)\n", r.config.StatsFilePath)
		if err := r.startFileMode(); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("overlay enabled but neither stats_api_url nor stats_file_path is configured")
	}

	// Start the Azuracast now-playing poller independently.
	if r.config.NowPlayingEnabled && r.config.NowPlayingAPIURL != "" {
		fmt.Printf("overlay: starting now-playing mode (url=%s interval=%s)\n",
			r.config.NowPlayingAPIURL, r.config.NowPlayingInterval)
		r.startNowPlayingMode()
	}

	return nil
}

// startAPIMode polls the Isley API and manages the plant ticker.
func (r *Renderer) startAPIMode() error {
	interval := r.config.StatsAPIInterval
	if interval == 0 {
		interval = 15 * time.Second
	}

	// Initial fetch before returning so the overlay has content immediately.
	r.fetchAndUpdate()

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				r.fetchAndUpdate()
			case <-r.stopCh:
				return
			}
		}
	}()

	if r.config.PlantTickerEnabled {
		tickerInterval := r.config.PlantTickerInterval
		if tickerInterval == 0 {
			tickerInterval = 10 * time.Second
		}
		go func() {
			t := time.NewTicker(tickerInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					r.rotatePlant()
				case <-r.stopCh:
					return
				}
			}
		}()
	}

	return nil
}

// startFileMode is the legacy path: read a local stats file periodically.
func (r *Renderer) startFileMode() error {
	interval := r.config.RefreshInterval
	if interval == 0 {
		interval = 5 * time.Second
	}

	if err := r.syncStatsFile(); err != nil {
		fmt.Printf("warning: initial stats read failed: %v\n", err)
	}

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := r.syncStatsFile(); err != nil {
					fmt.Printf("overlay: error reading stats file: %v\n", err)
				}
			case <-r.stopCh:
				return
			}
		}
	}()

	return nil
}

// startNowPlayingMode polls the Azuracast NowPlaying API on the configured interval.
func (r *Renderer) startNowPlayingMode() {
	interval := r.config.NowPlayingInterval
	if interval == 0 {
		interval = 15 * time.Second
	}

	// Initial fetch immediately.
	r.fetchNowPlaying()

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				r.fetchNowPlaying()
			case <-r.stopCh:
				return
			}
		}
	}()
}

// Stop shuts down all goroutines and removes temp files.
func (r *Renderer) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() { close(r.stopCh) })
	for _, p := range []string{
		r.plantPath,
		r.statsTempPath, r.statsRHPath, r.statsVPDPath,
		r.npArtistPath, r.npTitlePath,
	} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

// fetchAndUpdate calls the Isley API, extracts sensor readings and plant data,
// then writes the overlay temp files.
func (r *Renderer) fetchAndUpdate() {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, r.config.StatsAPIURL, nil)
	if err != nil {
		fmt.Printf("overlay: build request: %v\n", err)
		return
	}
	if r.config.StatsAPIKey != "" {
		req.Header.Set("X-API-KEY", r.config.StatsAPIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("overlay: API request failed: %v\n", err)
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Printf("overlay: read response: %v\n", err)
		return
	}

	if resp.StatusCode != http.StatusOK {
		fmt.Printf("overlay: API error body: %s\n", string(body))
		return
	}

	var data isleyResponse
	if err := json.Unmarshal(body, &data); err != nil {
		fmt.Printf("overlay: parse response: %v\n", err)
		return
	}

	// --- Stats overlay: one file per sensor line ----------------------------
	tempSensor := findSensorByID(data.Sensors, r.config.TempSensorID)
	humSensor := findSensorByID(data.Sensors, r.config.HumiditySensorID)
	vpdSensor := findSensorByID(data.Sensors, r.config.VPDSensorID)

	tempText := " "
	if tempSensor != nil {
		tempText = fmt.Sprintf("Temp: %.1f%s %s", tempSensor.Value, strings.TrimSpace(tempSensor.Unit), trendArrow(tempSensor.Trend))
	}
	rhText := " "
	if humSensor != nil {
		rhText = fmt.Sprintf("RH:   %.1f%s %s", humSensor.Value, strings.TrimSpace(humSensor.Unit), trendArrow(humSensor.Trend))
	}
	vpdText := " "
	if vpdSensor != nil {
		vpdText = fmt.Sprintf("VPD:  %.2f %s", vpdSensor.Value, trendArrow(vpdSensor.Trend))
	}

	for path, text := range map[string]string{
		r.statsTempPath: tempText,
		r.statsRHPath:   rhText,
		r.statsVPDPath:  vpdText,
	} {
		if err := atomicWriteFile(path, []byte(text)); err != nil {
			fmt.Printf("overlay: write stats file %s: %v\n", path, err)
		}
	}

	// --- Plant ticker --------------------------------------------------------
	if r.config.PlantTickerEnabled && len(data.Plants) > 0 {
		r.mu.Lock()
		r.plants = data.Plants
		if r.plantIndex >= len(r.plants) {
			r.plantIndex = 0
		}
		r.mu.Unlock()
		r.writePlantFile()
	}
}

// fetchNowPlaying polls the Azuracast NowPlaying API and writes per-line files:
// artist to npArtistPath and title to npTitlePath.
func (r *Renderer) fetchNowPlaying() {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, r.config.NowPlayingAPIURL, nil)
	if err != nil {
		fmt.Printf("overlay: now-playing build request: %v\n", err)
		return
	}
	// Azuracast requires Bearer auth when the station has is_public: false.
	if r.config.NowPlayingAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.config.NowPlayingAPIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("overlay: now-playing request failed: %v\n", err)
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Printf("overlay: now-playing read response: %v\n", err)
		return
	}

	if resp.StatusCode != http.StatusOK {
		fmt.Printf("overlay: now-playing API error %d: %s\n", resp.StatusCode, string(body))
		return
	}

	var data azuraNowPlayingResponse
	if err := json.Unmarshal(body, &data); err != nil {
		fmt.Printf("overlay: now-playing parse: %v\n", err)
		return
	}

	artist := strings.TrimSpace(data.NowPlaying.Song.Artist)
	title := strings.TrimSpace(data.NowPlaying.Song.Title)

	artistText := " "
	if artist != "" {
		artistText = artist
	}
	titleText := " "
	if title != "" {
		if len([]rune(title)) > 30 {
			title = string([]rune(title)[:30]) + "..."
		}
		titleText = title
	}

	for path, text := range map[string]string{
		r.npArtistPath: artistText,
		r.npTitlePath:  titleText,
	} {
		if err := atomicWriteFile(path, []byte(text)); err != nil {
			fmt.Printf("overlay: write now-playing file %s: %v\n", path, err)
		}
	}
}

// rotatePlant advances the plant index and rewrites the plant ticker file.
func (r *Renderer) rotatePlant() {
	r.mu.Lock()
	if len(r.plants) > 0 {
		r.plantIndex = (r.plantIndex + 1) % len(r.plants)
	}
	r.mu.Unlock()
	r.writePlantFile()
}

// writePlantFile writes the current plant entry to the plant ticker temp file.
func (r *Renderer) writePlantFile() {
	r.mu.Lock()
	if len(r.plants) == 0 {
		r.mu.Unlock()
		return
	}
	p := r.plants[r.plantIndex]
	r.mu.Unlock()

	line := fmt.Sprintf("%s  -  %s  -  Day %d", p.Name, p.BreederName, p.CurrentDay)

	if r.config.MoistureSensorSource != "" {
		for _, ls := range p.LinkedSensors {
			if ls.Source == r.config.MoistureSensorSource {
				line += fmt.Sprintf("  |  Soil: %.0f%s %s", ls.Value, strings.TrimSpace(ls.Unit), trendArrow(ls.Trend))
				break
			}
		}
	}

	if err := atomicWriteFile(r.plantPath, []byte(line)); err != nil {
		fmt.Printf("overlay: write plant file: %v\n", err)
	}
}

// syncStatsFile reads the legacy stats file and copies its content to the first
// stat line file that FFmpeg watches. Newlines in the source are collapsed to
// keep it on one line. The RH and VPD lines are left blank in file mode (they
// were not separate in the legacy format).
func (r *Renderer) syncStatsFile() error {
	data, err := os.ReadFile(r.config.StatsFilePath)
	if err != nil {
		return fmt.Errorf("read stats file: %w", err)
	}
	text := strings.ReplaceAll(strings.TrimSpace(string(data)), "\n", "  |  ")
	return atomicWriteFile(r.statsTempPath, []byte(text))
}

// GetFFmpegFilter returns the drawtext filter chain that FFmpeg splices into its
// filter graph. All filters use textfile=<path>:reload=1 so FFmpeg re-reads the
// file before each frame — no process restart needed when overlay content changes.
//
// Each logical line of multi-line content is rendered by a separate drawtext
// instance at a fixed y offset, avoiding multi-line textfile rendering differences
// across FFmpeg builds.
//
// Returned filters:
//   - Stats (3 sensor lines): stacked at the user-configured corner
//   - Plant ticker:           single line at bottom-centre
//   - Now playing (2 lines):  stacked at the now_playing_position corner
func (r *Renderer) GetFFmpegFilter(videoWidth, videoHeight int) string {
	if r == nil || r.config == nil || !r.config.Enabled {
		return ""
	}
	if r.statsTempPath == "" {
		return ""
	}

	shadowColor := r.config.ShadowColor
	if shadowColor == "" {
		shadowColor = "black"
	}

	// fontfile= is only added when font_file is set in config.
	fontPart := ""
	if r.config.FontFile != "" {
		fontPart = fmt.Sprintf("fontfile=%s:", escapeFilterPath(r.config.FontFile))
	}

	fontSize := r.config.FontSize
	if fontSize <= 0 {
		fontSize = 24
	}
	// lineStep is the vertical distance between successive overlay lines.
	// Using fontSize*1.4 gives a comfortable leading that works across fonts.
	lineStep := int(float64(fontSize) * 1.4)

	var filters []string

	baseFilter := func(path, x, y string) string {
		return fmt.Sprintf(
			"drawtext=%sfontsize=%d:fontcolor=%s:box=1:boxcolor=%s@0.5:boxborderw=4:x=%s:y=%s:textfile='%s':reload=1:expansion=none",
			fontPart, fontSize, r.config.FontColor, shadowColor,
			x, y, escapeFilterPath(path),
		)
	}

	// --- Stats overlay: 3 lines stacked at the configured corner ------------
	statsX, statsBaseY := positionBlock(r.config.Position, 3, lineStep)
	for i, path := range []string{r.statsTempPath, r.statsRHPath, r.statsVPDPath} {
		y := lineYExpr(r.config.Position, statsBaseY, i, lineStep)
		filters = append(filters, baseFilter(path, statsX, y))
	}

	// --- Plant ticker: single line at bottom-centre -------------------------
	if r.config.PlantTickerEnabled && r.plantPath != "" {
		tickerFilter := fmt.Sprintf(
			"drawtext=%sfontsize=%d:fontcolor=%s:box=1:boxcolor=%s@0.5:boxborderw=4:x=(w-text_w)/2:y=h-th-20:textfile='%s':reload=1:expansion=none",
			fontPart, fontSize, r.config.FontColor, shadowColor,
			escapeFilterPath(r.plantPath),
		)
		filters = append(filters, tickerFilter)
	}

	// --- Now-playing overlay: "Now Playing" label + artist (optional) + title
	if r.config.NowPlayingEnabled && r.npArtistPath != "" {
		staticLabel := func(text, x, y string) string {
			return fmt.Sprintf(
				"drawtext=%sfontsize=%d:fontcolor=%s:box=1:boxcolor=%s@0.5:boxborderw=4:x=%s:y=%s:text='%s'",
				fontPart, fontSize, r.config.FontColor, shadowColor, x, y, text,
			)
		}
		if r.config.NowPlayingHideArtist {
			// 2 lines: label + title
			npX, npBaseY := positionBlock(r.config.NowPlayingPosition, 2, lineStep)
			filters = append(filters, staticLabel("Now Playing", npX, lineYExpr(r.config.NowPlayingPosition, npBaseY, 0, lineStep)))
			filters = append(filters, baseFilter(r.npTitlePath, npX, lineYExpr(r.config.NowPlayingPosition, npBaseY, 1, lineStep)))
		} else {
			// 3 lines: label + artist + title
			npX, npBaseY := positionBlock(r.config.NowPlayingPosition, 3, lineStep)
			filters = append(filters, staticLabel("Now Playing", npX, lineYExpr(r.config.NowPlayingPosition, npBaseY, 0, lineStep)))
			for i, path := range []string{r.npArtistPath, r.npTitlePath} {
				y := lineYExpr(r.config.NowPlayingPosition, npBaseY, i+1, lineStep)
				filters = append(filters, baseFilter(path, npX, y))
			}
		}
	}

	return strings.Join(filters, ",")
}

// GetCurrentStats returns the content of the temperature stat line (used by the
// status API). Returns the temp line as a representative sample.
func (r *Renderer) GetCurrentStats() string {
	if r == nil || r.statsTempPath == "" {
		return ""
	}
	data, _ := os.ReadFile(r.statsTempPath)
	return string(data)
}

// --- helpers ----------------------------------------------------------------

// positionBlock returns the x expression and the base-y value (in pixels or as
// an FFmpeg expression fragment) for a block of numLines lines positioned
// according to 'position'. lineStep is the per-line height in pixels.
//
// For top-anchored positions the base-y is a plain integer (top pad); for
// bottom-anchored positions it encodes the offset from the bottom so that
// lineYExpr can build the correct FFmpeg expression.
func positionBlock(position string, numLines, lineStep int) (x, baseY string) {
	const pad = 10
	switch position {
	case "top-right":
		return fmt.Sprintf("w-text_w-%d", pad), fmt.Sprintf("%d", pad)
	case "bottom-left":
		// The bottom of the block sits 'pad' px above the frame bottom.
		// Line 0 starts at: h - numLines*lineStep - pad
		return fmt.Sprintf("%d", pad), fmt.Sprintf("h-%d", numLines*lineStep+pad)
	case "bottom-right":
		return fmt.Sprintf("w-text_w-%d", pad), fmt.Sprintf("h-%d", numLines*lineStep+pad)
	default: // top-left
		return fmt.Sprintf("%d", pad), fmt.Sprintf("%d", pad)
	}
}

// lineYExpr returns the FFmpeg y expression for line i within a block whose
// top-left corner starts at baseY. baseY is an FFmpeg arithmetic expression
// (possibly containing 'h').
func lineYExpr(position, baseY string, i, lineStep int) string {
	if i == 0 {
		return baseY
	}
	offset := i * lineStep
	// If baseY already contains 'h-N', extend as 'h-N+offset'.
	// For plain integer baseY, just add the offset.
	if strings.HasPrefix(baseY, "h-") {
		base := baseY[2:] // strip "h-"
		return fmt.Sprintf("h-%s+%d", base, offset)
	}
	// top-anchored: baseY is a plain integer string like "10"
	return fmt.Sprintf("%s+%d", baseY, offset)
}

// findSensorByID searches every zone and device in the API response for the
// sensor with the given numeric ID.
func findSensorByID(sensors map[string]map[string][]isleySensor, id int) *isleySensor {
	if id <= 0 {
		return nil
	}
	for _, zone := range sensors {
		for _, deviceSensors := range zone {
			for i := range deviceSensors {
				if deviceSensors[i].ID == id {
					return &deviceSensors[i]
				}
			}
		}
	}
	return nil
}

// trendArrow converts an Isley trend string to a display arrow.
func trendArrow(trend string) string {
	switch trend {
	case "up":
		return "↑"
	case "down":
		return "↓"
	default:
		return "→"
	}
}

// parsePosition returns FFmpeg arithmetic expressions for the x/y coordinates
// of an overlay. Kept for any callers outside this file; GetFFmpegFilter now
// uses positionBlock/lineYExpr internally.
func parsePosition(position string) (x, y string) {
	const pad = 10
	switch position {
	case "top-right":
		return fmt.Sprintf("w-text_w-%d", pad), fmt.Sprintf("%d", pad)
	case "bottom-left":
		return fmt.Sprintf("%d", pad), fmt.Sprintf("h-text_h-%d", pad)
	case "bottom-right":
		return fmt.Sprintf("w-text_w-%d", pad), fmt.Sprintf("h-text_h-%d", pad)
	default: // top-left
		return fmt.Sprintf("%d", pad), fmt.Sprintf("%d", pad)
	}
}

// atomicWriteFile writes data to path using a write-then-rename pattern so
// that FFmpeg never observes a truncated or partially-written file.
//
// FFmpeg's drawtext filter with reload=1 calls av_file_map() (which uses
// mmap(2) on Linux) to read the textfile on every frame. If we used a plain
// os.WriteFile the sequence would be: open(O_TRUNC) → file size = 0 → write
// → close. Any mmap that FFmpeg holds during the O_TRUNC step now covers a
// region beyond the end of the file; the next access to that region raises
// SIGBUS. Atomic rename eliminates the zero-size window: the destination path
// always points at a complete file (either the old one or the new one).
func atomicWriteFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// escapeFilterPath converts an OS path to a form safe for use inside an
// FFmpeg filter option value: backslashes become forward slashes and
// drive-letter colons are escaped so they are not mistaken for option separators.
func escapeFilterPath(p string) string {
	p = filepath.ToSlash(p)               // C:\foo\bar → C:/foo/bar
	p = strings.ReplaceAll(p, ":", "\\:") // C:/foo → C\:/foo
	return p
}
