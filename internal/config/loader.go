package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"growcast/internal/types"
)

// Loader handles configuration file loading and validation
type Loader struct {
	configPath string
}

// NewLoader creates a new configuration loader
func NewLoader(configPath string) *Loader {
	return &Loader{
		configPath: configPath,
	}
}

// Load reads and parses the configuration file
func (l *Loader) Load() (*types.Config, error) {
	data, err := os.ReadFile(l.configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	cfg := &types.Config{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	if err := l.Validate(cfg); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	l.applyDefaults(cfg)
	return cfg, nil
}

// Validate checks the configuration for required fields and valid values
func (l *Loader) Validate(cfg *types.Config) error {
	if len(cfg.Cameras) == 0 {
		return fmt.Errorf("at least one camera must be configured")
	}

	for id, cam := range cfg.Cameras {
		if cam.ID == "" {
			cam.ID = id
		}
		if cam.Name == "" {
			return fmt.Errorf("camera %s: name is required", id)
		}
		if cam.RTSPSURL == "" {
			return fmt.Errorf("camera %s: rtsps_url is required", id)
		}
	}

	if len(cfg.Scenes) == 0 {
		return fmt.Errorf("at least one scene must be configured")
	}

	for id, scene := range cfg.Scenes {
		if scene.ID == "" {
			scene.ID = id
		}
		if scene.Name == "" {
			return fmt.Errorf("scene %s: name is required", id)
		}
		if len(scene.Cameras) == 0 {
			return fmt.Errorf("scene %s: at least one camera must be specified", id)
		}
	}

	if len(cfg.Outputs) == 0 {
		return fmt.Errorf("at least one output must be configured")
	}

	for id, out := range cfg.Outputs {
		if out.ID == "" {
			out.ID = id
		}
		if out.Name == "" {
			return fmt.Errorf("output %s: name is required", id)
		}
		if out.URL == "" {
			return fmt.Errorf("output %s: url is required", id)
		}
		if out.Type == "" {
			return fmt.Errorf("output %s: type is required", id)
		}
		if strings.ContainsAny(out.Key, "|[]") {
			return fmt.Errorf("output %s: key contains invalid characters (| [ ])", id)
		}
	}

	if cfg.Overlay != nil && cfg.Overlay.Enabled {
		if cfg.Overlay.StatsAPIURL == "" && cfg.Overlay.StatsFilePath == "" {
			return fmt.Errorf("overlay is enabled but neither stats_api_url nor stats_file_path is configured")
		}
		if !isValidFFmpegColor(cfg.Overlay.FontColor) {
			return fmt.Errorf("overlay.font_color %q is not a valid color", cfg.Overlay.FontColor)
		}
		if cfg.Overlay.ShadowColor != "" && !isValidFFmpegColor(cfg.Overlay.ShadowColor) {
			return fmt.Errorf("overlay.shadow_color %q is not a valid color", cfg.Overlay.ShadowColor)
		}
	}

	return nil
}

// isValidFFmpegColor returns true if s is a safe FFmpeg color value:
// a named color (letters only) or a hex color (#RGB, #RRGGBB, #RRGGBBAA).
func isValidFFmpegColor(s string) bool {
	if s == "" {
		return true
	}
	if matched, _ := regexp.MatchString(`^#?[0-9a-fA-F]{3,8}$`, s); matched {
		return true
	}
	if matched, _ := regexp.MatchString(`^[a-zA-Z]+$`, s); matched {
		return true
	}
	return false
}

// applyDefaults sets sensible defaults for optional fields
func (l *Loader) applyDefaults(cfg *types.Config) {
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = "ffmpeg"
	}

	if cfg.FFprobeePath == "" {
		cfg.FFprobeePath = "ffprobe"
	}

	if cfg.HealthCheck.Interval == 0 {
		cfg.HealthCheck.Interval = 30 * time.Second
	}

	if cfg.HealthCheck.ConnectionTimeout == 0 {
		cfg.HealthCheck.ConnectionTimeout = 10 * time.Second
	}

	if cfg.HealthCheck.MaxRetries == 0 {
		cfg.HealthCheck.MaxRetries = 3
	}

	if cfg.SceneSwitch.Interval == 0 {
		cfg.SceneSwitch.Interval = 5 * time.Minute
	}

	// Scene transition defaults for smooth streaming
	if cfg.SceneSwitch.PreWarmupDuration == 0 {
		cfg.SceneSwitch.PreWarmupDuration = 2 * time.Second
	}

	if cfg.SceneSwitch.OutputTransitionTime == 0 {
		cfg.SceneSwitch.OutputTransitionTime = 500 * time.Millisecond
	}

	if cfg.SceneSwitch.ForceShutdownTimeout == 0 {
		cfg.SceneSwitch.ForceShutdownTimeout = 5 * time.Second
	}

	if cfg.SceneSwitch.RTSPConnectionTimeout == 0 {
		cfg.SceneSwitch.RTSPConnectionTimeout = 5 * time.Second
	}

	if cfg.SceneSwitch.ZMQAddress == "" {
		cfg.SceneSwitch.ZMQAddress = "tcp://127.0.0.1:5555"
	}

	if cfg.Relay.MediamtxPath == "" {
		cfg.Relay.MediamtxPath = "mediamtx"
	}

	if cfg.Relay.LocalPort == 0 {
		cfg.Relay.LocalPort = 1935
	}

	if cfg.Relay.PathName == "" {
		cfg.Relay.PathName = "live/scene"
	}

	if cfg.API.Host == "" {
		cfg.API.Host = "0.0.0.0"
	}

	if cfg.API.Port == 0 {
		cfg.API.Port = 8080
	}

	for _, cam := range cfg.Cameras {
		if cam.Width == 0 {
			cam.Width = 1920
		}
		if cam.Height == 0 {
			cam.Height = 1080
		}
	}

	if cfg.Overlay != nil && cfg.Overlay.FontSize == 0 {
		cfg.Overlay.FontSize = 24
	}

	if cfg.Overlay != nil && cfg.Overlay.RefreshInterval == 0 {
		cfg.Overlay.RefreshInterval = 5 * time.Second
	}

	if cfg.Overlay != nil && cfg.Overlay.FontColor == "" {
		cfg.Overlay.FontColor = "white"
	}

	if cfg.Overlay != nil && cfg.Overlay.Position == "" {
		cfg.Overlay.Position = "top-left"
	}

	if cfg.Overlay != nil && cfg.Overlay.StatsAPIInterval == 0 {
		cfg.Overlay.StatsAPIInterval = 15 * time.Second
	}

	if cfg.Overlay != nil && cfg.Overlay.PlantTickerInterval == 0 {
		cfg.Overlay.PlantTickerInterval = 10 * time.Second
	}

	if cfg.Overlay != nil && cfg.Overlay.NowPlayingInterval == 0 {
		cfg.Overlay.NowPlayingInterval = 15 * time.Second
	}

	if cfg.Overlay != nil && cfg.Overlay.NowPlayingPosition == "" {
		cfg.Overlay.NowPlayingPosition = "bottom-left"
	}

	// Set default encoding parameters
	if cfg.Encoding.Bitrate == "" {
		cfg.Encoding.Bitrate = "5000k"
	}
	if cfg.Encoding.Preset == "" {
		cfg.Encoding.Preset = "veryfast"
	}

	// Hardware acceleration defaults
	if cfg.HWAccel.Enabled && cfg.HWAccel.Device == "" {
		cfg.HWAccel.Device = "0"
	}
	if cfg.HWAccel.Enabled && cfg.HWAccel.Type == "" {
		cfg.HWAccel.Type = "nvenc"
	}
}

// FromEnv creates a Config from environment variables (overrides file config)
func FromEnv(cfg *types.Config) {
	// Allow environment variables to override config values
	if logLevel := os.Getenv("GROWCAST_LOG_LEVEL"); logLevel != "" {
		cfg.LogLevel = logLevel
	}

	if ffmpegPath := os.Getenv("GROWCAST_FFMPEG_PATH"); ffmpegPath != "" {
		cfg.FFmpegPath = ffmpegPath
	}

	if apiPort := os.Getenv("GROWCAST_API_PORT"); apiPort != "" {
		cfg.API.Enabled = true
	}
}

// GetDefaultConfigPath returns the default config file path
func GetDefaultConfigPath() string {
	// Check common locations
	paths := []string{
		"config.yaml",
		"config.yml",
		filepath.Join(os.ExpandEnv("$HOME"), ".growcast", "config.yaml"),
		"/etc/growcast/config.yaml",
	}

	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	return "config.yaml"
}
