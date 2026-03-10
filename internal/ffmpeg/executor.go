package ffmpeg

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

// Executor manages FFmpeg process execution
type Executor struct {
	ffmpegPath  string
	ffprobePath string
}

// NewExecutor creates a new FFmpeg executor
func NewExecutor(ffmpegPath, ffprobePath string) *Executor {
	return &Executor{
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
	}
}

// Process represents a running FFmpeg process
type Process struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderr     io.ReadCloser
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	StderrChan chan string
	DoneChan   chan error
}

// RunCommand executes an FFmpeg command with the given arguments
func (e *Executor) RunCommand(ctx context.Context, args ...string) (*Process, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cmdCtx, e.ffmpegPath, args...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to start ffmpeg: %w", err)
	}

	proc := &Process{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		cancel:     cancel,
		StderrChan: make(chan string, 100),
		DoneChan:   make(chan error, 1),
	}

	// Stream stderr output to channel
	proc.wg.Add(1)
	go proc.streamStderr()

	// Wait for process to complete
	proc.wg.Add(1)
	go proc.waitForCompletion()

	return proc, nil
}

// streamStderr reads stderr line by line and sends to channel.
// It uses a custom scanner that treats a lone \r as a line terminator in
// addition to \n and \r\n. FFmpeg uses bare \r for its progress stats
// (frame= fps= ...) when writing to a pipe, so without this they are never
// delivered and the stall detector in monitorProcess would never see activity.
func (p *Process) streamStderr() {
	defer p.wg.Done()
	scanner := bufio.NewScanner(p.stderr)
	scanner.Split(scanLinesOrCR)
	for scanner.Scan() {
		select {
		case p.StderrChan <- scanner.Text():
		default:
			// Discard if channel is full to prevent blocking
		}
	}
	close(p.StderrChan)
}

// scanLinesOrCR is a bufio.SplitFunc that splits on \n, \r\n, or lone \r.
func scanLinesOrCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\n':
			line := data[:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			return i + 1, line, nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				// Lone \r — use as terminator.
				return i + 1, data[:i], nil
			}
			// \r at end of buffer; wait for more data unless at EOF.
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// waitForCompletion waits for the process to finish
func (p *Process) waitForCompletion() {
	defer p.wg.Done()
	err := p.cmd.Wait()
	p.DoneChan <- err
}

// StopWithTimeout gracefully stops the FFmpeg process with a custom timeout
func (p *Process) StopWithTimeout(timeout time.Duration) error {
	// Send 'q' command to stdin to gracefully quit
	if p.stdin != nil {
		p.stdin.Write([]byte("q\n"))
		p.stdin.Close()
	}

	// Wait with timeout
	done := make(chan error, 1)
	go func() {
		p.wg.Wait()
		done <- nil
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		// Force kill if graceful shutdown didn't work
		p.cancel()
		p.wg.Wait()
		return fmt.Errorf("ffmpeg process force-killed after timeout")
	}
}

// Stop gracefully stops the FFmpeg process with default 5 second timeout
func (p *Process) Stop() error {
	return p.StopWithTimeout(5 * time.Second)
}

// ForceStop immediately kills the FFmpeg process without waiting for a graceful
// shutdown. Use this when the process is confirmed stuck (e.g. watchdog detected
// a stalled filtergraph) and the graceful wait would just waste recovery time.
func (p *Process) ForceStop() {
	p.cancel()
	p.wg.Wait()
}

// StdoutPipe returns the stdout pipe for reading process output
func (p *Process) StdoutPipe() io.ReadCloser {
	return p.stdout
}

// CommandBuilder builds FFmpeg command arguments
type CommandBuilder struct {
	args []string
}

// NewCommandBuilder creates a new command builder
func NewCommandBuilder() *CommandBuilder {
	return &CommandBuilder{
		args: []string{"-hide_banner", "-loglevel", "info"},
	}
}

// Input adds an input source
func (cb *CommandBuilder) Input(source string) *CommandBuilder {
	cb.args = append(cb.args, "-i", source)
	return cb
}

// InputWithOptions adds an input with options
func (cb *CommandBuilder) InputWithOptions(source string, opts ...string) *CommandBuilder {
	for _, opt := range opts {
		cb.args = append(cb.args, opt)
	}
	cb.args = append(cb.args, "-i", source)
	return cb
}

// VideoCodec sets video codec
func (cb *CommandBuilder) VideoCodec(codec string) *CommandBuilder {
	cb.args = append(cb.args, "-c:v", codec)
	return cb
}

// AudioCodec sets audio codec
func (cb *CommandBuilder) AudioCodec(codec string) *CommandBuilder {
	cb.args = append(cb.args, "-c:a", codec)
	return cb
}

// Bitrate sets output bitrate
func (cb *CommandBuilder) Bitrate(bitrate string) *CommandBuilder {
	cb.args = append(cb.args, "-b:v", bitrate)
	return cb
}

// Preset sets encoding preset (ultrafast, superfast, veryfast, faster, fast, medium, slow)
func (cb *CommandBuilder) Preset(preset string) *CommandBuilder {
	cb.args = append(cb.args, "-preset", preset)
	return cb
}

// FilterComplex adds a complex filter graph
func (cb *CommandBuilder) FilterComplex(filter string) *CommandBuilder {
	cb.args = append(cb.args, "-filter_complex", filter)
	return cb
}

// AudioFilter adds an audio filter
func (cb *CommandBuilder) AudioFilter(filter string) *CommandBuilder {
	cb.args = append(cb.args, "-af", filter)
	return cb
}

// VideoFilter adds a video filter
func (cb *CommandBuilder) VideoFilter(filter string) *CommandBuilder {
	cb.args = append(cb.args, "-vf", filter)
	return cb
}

// FrameRate sets output frame rate
func (cb *CommandBuilder) FrameRate(fps string) *CommandBuilder {
	cb.args = append(cb.args, "-r", fps)
	return cb
}

// Scale sets output resolution
func (cb *CommandBuilder) Scale(width, height int) *CommandBuilder {
	cb.args = append(cb.args, "-s", fmt.Sprintf("%dx%d", width, height))
	return cb
}

// Format sets output format/container
func (cb *CommandBuilder) Format(format string) *CommandBuilder {
	cb.args = append(cb.args, "-f", format)
	return cb
}

// Output adds an output destination
func (cb *CommandBuilder) Output(destination string) *CommandBuilder {
	cb.args = append(cb.args, destination)
	return cb
}

// Pipe outputs to pipe
func (cb *CommandBuilder) Pipe() *CommandBuilder {
	cb.args = append(cb.args, "-")
	return cb
}

// Args returns the built command arguments
func (cb *CommandBuilder) Args() []string {
	return cb.args
}

// RawArg adds a raw argument
func (cb *CommandBuilder) RawArg(arg string) *CommandBuilder {
	cb.args = append(cb.args, arg)
	return cb
}

// RawArgs adds multiple raw arguments
func (cb *CommandBuilder) RawArgs(args ...string) *CommandBuilder {
	cb.args = append(cb.args, args...)
	return cb
}

// Overwrite sets output overwrite flag
func (cb *CommandBuilder) Overwrite() *CommandBuilder {
	cb.args = append(cb.args, "-y")
	return cb
}

// StrictOptions enables strict compliance checking
func (cb *CommandBuilder) StrictOptions() *CommandBuilder {
	cb.args = append(cb.args, "-strict", "-2")
	return cb
}

// NoAudio disables audio
func (cb *CommandBuilder) NoAudio() *CommandBuilder {
	cb.args = append(cb.args, "-an")
	return cb
}

// NoVideo disables video
func (cb *CommandBuilder) NoVideo() *CommandBuilder {
	cb.args = append(cb.args, "-vn")
	return cb
}

// ConnectTimeout sets connection timeout for network streams
func (cb *CommandBuilder) ConnectTimeout(seconds int) *CommandBuilder {
	cb.args = append(cb.args, "-rtsp_transport", "tcp", "-connect_timeout", fmt.Sprintf("%d", seconds*1000000))
	return cb
}

// Build returns the complete argument list
func (cb *CommandBuilder) Build() []string {
	return cb.args
}
