package types

import (
	"time"
)

// Camera represents a UniFi camera configuration and state
type Camera struct {
	ID          string    `yaml:"id" json:"id"`
	Name        string    `yaml:"name" json:"name"`
	RTSPSURL    string    `yaml:"rtsps_url" json:"rtsps_url"`
	Username    string    `yaml:"username" json:"username"`
	Password    string    `yaml:"password" json:"-"`
	Enabled     bool      `yaml:"enabled" json:"enabled"`
	X           int       `yaml:"x" json:"x"`             // Position in grid (x)
	Y           int       `yaml:"y" json:"y"`             // Position in grid (y)
	Width       int       `yaml:"width" json:"width"`     // Width in pixels
	Height      int       `yaml:"height" json:"height"`   // Height in pixels
	Active      bool      `json:"active"`                 // Current streaming state
	LastError   string    `json:"last_error,omitempty"`   // Last error message
	LastHealthy time.Time `json:"last_healthy,omitempty"` // Last successful connection
}

// Scene represents a camera scene/layout
type Scene struct {
	ID      string   `yaml:"id" json:"id"`
	Name    string   `yaml:"name" json:"name"`
	Cameras []string `yaml:"cameras" json:"cameras"` // Camera IDs in this scene
	Layout  string   `yaml:"layout" json:"layout"`   // "single", "pip", "grid"
}

// Output represents a streaming output destination
type Output struct {
	ID      string `yaml:"id" json:"id"`
	Name    string `yaml:"name" json:"name"`
	Type    string `yaml:"type" json:"type"` // "rtmp", "rtmps", "hls"
	URL     string `yaml:"url" json:"url"`   // Streaming URL
	Key     string `yaml:"key" json:"-"`     // Stream key/secret
	Enabled bool   `yaml:"enabled" json:"enabled"`
}

// EncodingConfig holds encoder parameters that apply globally to all outputs.
// Because a single FFmpeg process encodes once and fans out to all destinations
// via the tee muxer, these settings cannot be per-output.
type EncodingConfig struct {
	Bitrate         string `yaml:"bitrate" json:"bitrate"`                   // e.g. "5000k"
	Preset          string `yaml:"preset" json:"preset"`                     // ffmpeg preset: ultrafast…slow (or NVENC p1–p7)
	KeyframeSeconds int    `yaml:"keyframe_seconds" json:"keyframe_seconds"` // GOP size in seconds (0 = auto)
	X264Params      string `yaml:"x264_params" json:"x264_params"`           // Additional x264 params (e.g. "bframes=0"); ignored when NVENC is active
}

// HWAccelConfig controls hardware-accelerated encoding and decoding.
// Currently only NVIDIA NVENC/CUVID is supported (type: "nvenc").
//
// Encode path (always on when enabled=true):
//
//	Adds hwupload_cuda to the filter chain and uses h264_nvenc.
//
// Decode path (requires decode: true in addition):
//
//	Adds -hwaccel cuda -c:v h264_cuvid per camera input and hwdownload,format=yuv420p
//	at the start of the filter chain so software filters (scale, hstack, zmq, etc.)
//	receive ordinary CPU-side frames.
type HWAccelConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Type    string `yaml:"type" json:"type"`     // "nvenc" (only supported value for now)
	Device  string `yaml:"device" json:"device"` // GPU device index, e.g. "0"
	Decode  bool   `yaml:"decode" json:"decode"` // Also use GPU for RTSP H.264 decoding (h264_cuvid)
}

// Overlay represents text overlay configuration (e.g., stats)
type Overlay struct {
	Enabled         bool          `yaml:"enabled" json:"enabled"`
	StatsFilePath   string        `yaml:"stats_file_path" json:"stats_file_path"`
	Position        string        `yaml:"position" json:"position"`   // "top-left", "top-right", "bottom-left", "bottom-right"
	FontFile        string        `yaml:"font_file" json:"font_file"` // path to a .ttf font file; empty = FFmpeg default (Sans)
	FontSize        int           `yaml:"font_size" json:"font_size"`
	FontColor       string        `yaml:"font_color" json:"font_color"` // e.g. "white"
	ShadowColor     string        `yaml:"shadow_color" json:"shadow_color"`
	RefreshInterval time.Duration `yaml:"refresh_interval" json:"refresh_interval"` // How often to read stats file (legacy file mode)

	// Isley API settings — when set, these override stats_file_path
	StatsAPIURL      string        `yaml:"stats_api_url" json:"stats_api_url"`
	StatsAPIInterval time.Duration `yaml:"stats_api_interval" json:"stats_api_interval"` // How often to poll the API
	StatsAPIKey      string        `yaml:"stats_api_key" json:"-"`                       // Sent as X-API-KEY header

	// Sensor IDs to use for each metric (from the Isley API sensors array)
	TempSensorID     int `yaml:"temp_sensor_id" json:"temp_sensor_id"`
	HumiditySensorID int `yaml:"humidity_sensor_id" json:"humidity_sensor_id"`
	VPDSensorID      int `yaml:"vpd_sensor_id" json:"vpd_sensor_id"`

	// Plant ticker — scrolls plant info along the bottom of the frame
	PlantTickerEnabled   bool          `yaml:"plant_ticker_enabled" json:"plant_ticker_enabled"`
	PlantTickerInterval  time.Duration `yaml:"plant_ticker_interval" json:"plant_ticker_interval"`   // How long each plant is displayed
	MoistureSensorSource string        `yaml:"moisture_sensor_source" json:"moisture_sensor_source"` // Device name/IP of the moisture sensor hub; when set, shows soil moisture in the plant ticker

	// Azuracast now-playing overlay — polls the station's NowPlaying API and shows
	// the current artist and track title as a stacked two-line overlay.
	NowPlayingEnabled    bool          `yaml:"now_playing_enabled" json:"now_playing_enabled"`
	NowPlayingAPIURL     string        `yaml:"now_playing_api_url" json:"now_playing_api_url"`         // e.g. https://radio.example.com/api/nowplaying/station_slug
	NowPlayingAPIKey     string        `yaml:"now_playing_api_key" json:"-"`                           // Azuracast API key (required when station is_public: false)
	NowPlayingInterval   time.Duration `yaml:"now_playing_interval" json:"now_playing_interval"`       // How often to poll (default 15s)
	NowPlayingPosition   string        `yaml:"now_playing_position" json:"now_playing_position"`       // corner: top-left/top-right/bottom-left/bottom-right
	NowPlayingHideArtist bool          `yaml:"now_playing_hide_artist" json:"now_playing_hide_artist"` // hide artist name, show title only (default false)
}

// AudioSource represents an external audio stream configuration
type AudioSource struct {
	Enabled        bool    `yaml:"enabled" json:"enabled"`
	URL            string  `yaml:"url" json:"url"`                         // Audio stream URL (HTTP, RTMP, etc.)
	Format         string  `yaml:"format" json:"format"`                   // Input format (e.g., "mp3", "aac", leave empty for auto-detect)
	Volume         float64 `yaml:"volume" json:"volume"`                   // Volume multiplier (1.0 = 100%, 0.5 = 50%, etc.)
	SampleRate     int     `yaml:"sample_rate" json:"sample_rate"`         // Target sample rate (default: 44100)
	Channels       int     `yaml:"channels" json:"channels"`               // Number of audio channels (default: 2 for stereo)
	Reconnect      bool    `yaml:"reconnect" json:"reconnect"`             // Auto-reconnect on connection loss
	ReconnectDelay int     `yaml:"reconnect_delay" json:"reconnect_delay"` // Delay between reconnect attempts in seconds
}

// Config represents the application configuration
type Config struct {
	Version      string             `yaml:"version" json:"version"`
	Cameras      map[string]*Camera `yaml:"cameras" json:"cameras"`
	Scenes       map[string]*Scene  `yaml:"scenes" json:"scenes"`
	Outputs      map[string]*Output `yaml:"outputs" json:"outputs"`
	Encoding     EncodingConfig     `yaml:"encoding" json:"encoding"`
	HWAccel      HWAccelConfig      `yaml:"hardware_acceleration" json:"hardware_acceleration"`
	Overlay      *Overlay           `yaml:"overlay" json:"overlay"`
	AudioSource  *AudioSource       `yaml:"audio_source" json:"audio_source"`
	SceneSwitch  SceneSwitchConfig  `yaml:"scene_switch" json:"scene_switch"`
	HealthCheck  HealthCheckConfig  `yaml:"health_check" json:"health_check"`
	Relay        RelayConfig        `yaml:"relay" json:"relay"`
	API          APIConfig          `yaml:"api" json:"api"`
	LogLevel     string             `yaml:"log_level" json:"log_level"`
	FFmpegPath   string             `yaml:"ffmpeg_path" json:"ffmpeg_path"`
	FFprobeePath string             `yaml:"ffprobe_path" json:"ffprobe_path"`
}

// SceneSwitchConfig controls automatic scene switching
type SceneSwitchConfig struct {
	Enabled               bool          `yaml:"enabled" json:"enabled"`
	SceneOrder            []string      `yaml:"scene_order" json:"scene_order"` // Ordered list of scene IDs
	DefaultScene          string        `yaml:"default_scene" json:"default_scene"`
	Interval              time.Duration `yaml:"interval" json:"interval"`
	PreWarmupDuration     time.Duration `yaml:"pre_warmup_duration" json:"pre_warmup_duration"`         // Duration to warm new process before stopping old one
	OutputTransitionTime  time.Duration `yaml:"output_transition_time" json:"output_transition_time"`   // Grace period for output handoff
	ForceShutdownTimeout  time.Duration `yaml:"force_shutdown_timeout" json:"force_shutdown_timeout"`   // Max time to wait for graceful shutdown before force kill
	EnableStreamOverlap   bool          `yaml:"enable_stream_overlap" json:"enable_stream_overlap"`     // Enable overlapping streams during transition
	RTSPConnectionTimeout time.Duration `yaml:"rtsp_connection_timeout" json:"rtsp_connection_timeout"` // Timeout for RTSP connections
	ZMQAddress            string        `yaml:"zmq_address" json:"zmq_address"`                         // ZMQ address for runtime scene switching via streamselect
}

// HealthCheckConfig controls camera health monitoring
type HealthCheckConfig struct {
	Enabled           bool          `yaml:"enabled" json:"enabled"`
	Interval          time.Duration `yaml:"interval" json:"interval"`
	ConnectionTimeout time.Duration `yaml:"connection_timeout" json:"connection_timeout"`
	MaxRetries        int           `yaml:"max_retries" json:"max_retries"`
}

// APIConfig controls the control API
type APIConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Host    string `yaml:"host" json:"host"`
	Port    int    `yaml:"port" json:"port"`
	APIKey  string `yaml:"api_key" json:"-"`
}

// RelayConfig controls the local RTMP relay server (mediamtx)
type RelayConfig struct {
	Enabled      bool   `yaml:"enabled" json:"enabled"`
	MediamtxPath string `yaml:"mediamtx_path" json:"mediamtx_path"` // path to mediamtx binary
	LocalPort    int    `yaml:"local_port" json:"local_port"`       // local RTMP listen port (default 1935)
	PathName     string `yaml:"path_name" json:"path_name"`         // RTMP path name (default "live/scene")
}

// StreamState tracks the state of a camera stream
type StreamState struct {
	CameraID      string
	IsActive      bool
	FramesDropped int64
	BytesSent     int64
	LastError     string
	LastUpdated   time.Time
}
