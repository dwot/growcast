package camera

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"growcast/internal/ffmpeg"
	"growcast/internal/types"
	"growcast/internal/util"
)

// Manager handles camera feed management and health checks
type Manager struct {
	cameras      map[string]*types.Camera
	ffmpegExec   *ffmpeg.Executor
	processes    map[string]*ffmpeg.Process
	mu           sync.RWMutex
	healthCheck  *HealthChecker
	reconnecting map[string]bool
}

// NewManager creates a new camera manager
func NewManager(ffmpegExec *ffmpeg.Executor) *Manager {
	return &Manager{
		cameras:      make(map[string]*types.Camera),
		ffmpegExec:   ffmpegExec,
		processes:    make(map[string]*ffmpeg.Process),
		reconnecting: make(map[string]bool),
		healthCheck:  NewHealthChecker(ffmpegExec),
	}
}

// SetCameras sets the camera configuration
func (m *Manager) SetCameras(cameras map[string]*types.Camera) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cameras = cameras
}

// GetCamera returns a camera by ID
func (m *Manager) GetCamera(cameraID string) (*types.Camera, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	cam, exists := m.cameras[cameraID]
	if !exists {
		return nil, fmt.Errorf("camera not found: %s", cameraID)
	}
	return cam, nil
}

// GetAllCameras returns all configured cameras
func (m *Manager) GetAllCameras() map[string]*types.Camera {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Return a copy
	result := make(map[string]*types.Camera)
	for k, v := range m.cameras {
		result[k] = v
	}
	return result
}

// StartHealthCheck starts background health checking
func (m *Manager) StartHealthCheck(ctx context.Context, config *types.HealthCheckConfig) {
	if !config.Enabled {
		return
	}

	go func() {
		ticker := time.NewTicker(config.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.checkAllCameras(ctx, config)
			}
		}
	}()
}

// checkAllCameras performs health checks on all cameras
func (m *Manager) checkAllCameras(ctx context.Context, config *types.HealthCheckConfig) {
	cameras := m.GetAllCameras()

	var wg sync.WaitGroup
	for camID, cam := range cameras {
		if !cam.Enabled {
			continue
		}

		wg.Add(1)
		go func(id string, c *types.Camera) {
			defer wg.Done()
			m.healthCheck.Check(ctx, c, config)
		}(camID, cam)
	}

	wg.Wait()
}

// GetRTSPSURL returns the RTSPS URL with credentials for a camera
func (m *Manager) GetRTSPSURL(cameraID string) (string, error) {
	cam, err := m.GetCamera(cameraID)
	if err != nil {
		return "", err
	}

	parsedURL, err := url.Parse(cam.RTSPSURL)
	if err != nil {
		return "", fmt.Errorf("invalid RTSPS URL: %w", err)
	}

	if cam.Username != "" && cam.Password != "" {
		parsedURL.User = url.UserPassword(cam.Username, cam.Password)
	}

	return parsedURL.String(), nil
}

// HealthChecker performs health checks on cameras
type HealthChecker struct {
	ffmpegExec *ffmpeg.Executor
}

// NewHealthChecker creates a new health checker
func NewHealthChecker(ffmpegExec *ffmpeg.Executor) *HealthChecker {
	return &HealthChecker{
		ffmpegExec: ffmpegExec,
	}
}

// Check performs a health check on a camera
func (hc *HealthChecker) Check(ctx context.Context, cam *types.Camera, config *types.HealthCheckConfig) {
	parsedURL, err := url.Parse(cam.RTSPSURL)
	if err != nil {
		cam.LastError = fmt.Sprintf("invalid URL: %v", util.RedactURL(cam.RTSPSURL))
		return
	}

	if cam.Username != "" && cam.Password != "" {
		parsedURL.User = url.UserPassword(cam.Username, cam.Password)
	}

	rtspURL := parsedURL.String()

	// Try to connect with ffprobe or ffmpeg
	var lastErr error
	for i := 0; i < config.MaxRetries; i++ {
		ctx, cancel := context.WithTimeout(ctx, config.ConnectionTimeout)
		err := hc.testConnection(ctx, rtspURL)
		cancel()

		if err == nil {
			cam.LastHealthy = time.Now()
			cam.LastError = ""
			return
		}
		lastErr = err
	}

	cam.LastError = fmt.Sprintf("health check failed after %d retries: %v", config.MaxRetries, util.RedactURL(lastErr.Error()))
}

// testConnection tests if a camera stream is accessible
func (hc *HealthChecker) testConnection(ctx context.Context, rtspURL string) error {
	// Use ffmpeg to test the connection
	// We only probe for a few seconds, not full decode
	args := ffmpeg.NewCommandBuilder().
		ConnectTimeout(5).
		InputWithOptions(rtspURL, "-rtsp_transport", "tcp").
		NoAudio().
		NoVideo().
		RawArg("-t").
		RawArg("1").
		Output("pipe:1").
		Build()

	proc, err := hc.ffmpegExec.RunCommand(ctx, args...)
	if err != nil {
		return fmt.Errorf("failed to start ffmpeg: %w", err)
	}

	// Wait for process to complete with timeout
	select {
	case <-ctx.Done():
		proc.Stop()
		return ctx.Err()
	case err := <-proc.DoneChan:
		return err
	}
}

// StopAll stops all active camera processes
func (m *Manager) StopAll(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var lastErr error
	for cameraID, proc := range m.processes {
		if proc != nil {
			if err := proc.Stop(); err != nil {
				lastErr = err
				fmt.Printf("error stopping camera %s: %v\n", cameraID, err)
			}
		}
	}

	m.processes = make(map[string]*ffmpeg.Process)
	return lastErr
}
