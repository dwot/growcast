package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"growcast/internal/api"
	"growcast/internal/camera"
	"growcast/internal/config"
	"growcast/internal/ffmpeg"
	"growcast/internal/overlay"
	"growcast/internal/scene"
	"growcast/internal/util"
)

var version = "0.0.1"

func main() {
	// Parse command-line flags
	configPath := flag.String("config", "", "Path to config file")
	logLevel := flag.String("log-level", "info", "Log level (debug, info, warn, error)")
	showVersion := flag.Bool("version", false, "Show version and exit")

	flag.Parse()

	if *showVersion {
		fmt.Printf("growcast v%s\n", version)
		os.Exit(0)
	}

	// Load configuration
	if *configPath == "" {
		*configPath = config.GetDefaultConfigPath()
	}

	fmt.Printf("Loading configuration from: %s\n", *configPath)

	loader := config.NewLoader(*configPath)
	cfg, err := loader.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		os.Exit(1)
	}

	// Override with environment variables
	config.FromEnv(cfg)

	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}

	fmt.Printf("Starting growcast v%s (log level: %s)\n", version, cfg.LogLevel)

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize FFmpeg executor
	ffmpegExec := ffmpeg.NewExecutor(cfg.FFmpegPath, cfg.FFprobeePath)

	// Initialize camera manager
	cameraManager := camera.NewManager(ffmpegExec)
	cameraManager.SetCameras(cfg.Cameras)

	// Start health checks if enabled
	if cfg.HealthCheck.Enabled {
		fmt.Println("Starting camera health checks...")
		cameraManager.StartHealthCheck(ctx, &cfg.HealthCheck)
	}

	// Initialize overlay renderer if enabled
	var overlayRenderer *overlay.Renderer
	if cfg.Overlay != nil && cfg.Overlay.Enabled {
		fmt.Println("Initializing overlay renderer...")
		overlayRenderer = overlay.NewRenderer(cfg.Overlay)
		if err := overlayRenderer.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to start overlay: %v\n", err)
			overlayRenderer = nil
		}
	}

	// Log audio source configuration
	if cfg.AudioSource != nil && cfg.AudioSource.Enabled {
		fmt.Printf("Audio source enabled: %s\n", util.RedactURL(cfg.AudioSource.URL))
	}

	// Initialize scene orchestrator
	fmt.Printf("Initializing scene orchestrator (ZMQ address: %s)...\n", cfg.SceneSwitch.ZMQAddress)
	if cfg.HWAccel.Enabled {
		fmt.Printf("Hardware acceleration enabled: type=%s device=%s decode=%v\n",
			cfg.HWAccel.Type, cfg.HWAccel.Device, cfg.HWAccel.Decode)
	}
	sceneOrchestrator := scene.NewOrchestrator(
		cfg.Scenes,
		cfg.Cameras,
		cfg.Outputs,
		cfg.Encoding,
		cfg.HWAccel,
		&cfg.SceneSwitch,
		ffmpegExec,
		overlayRenderer,
		cfg.AudioSource,
		cameraManager,
	)

	// Start the orchestrator
	if err := sceneOrchestrator.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to start orchestrator: %v\n", err)
		os.Exit(1)
	}

	// Start API server if enabled
	var apiServer *api.Server
	if cfg.API.Enabled {
		fmt.Printf("Starting API server on %s:%d\n", cfg.API.Host, cfg.API.Port)
		apiServer = api.NewServer(&cfg.API, sceneOrchestrator, cameraManager)
		go func() {
			if err := apiServer.Start(); err != nil && err.Error() != "http: Server closed" {
				fmt.Fprintf(os.Stderr, "API server error: %v\n", err)
			}
		}()
	}

	// Monitor scene status updates
	go monitorSceneStatus(sceneOrchestrator)

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("Growcast is running. Press Ctrl+C to stop.")

	<-sigChan
	fmt.Println("\nShutting down gracefully...")

	if overlayRenderer != nil {
		overlayRenderer.Stop()
	}

	if err := sceneOrchestrator.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "Error stopping orchestrator: %v\n", err)
	}

	if err := cameraManager.StopAll(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error stopping cameras: %v\n", err)
	}

	if apiServer != nil {
		if err := apiServer.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "Error stopping API server: %v\n", err)
		}
	}

	cancel()
	fmt.Println("Growcast shutdown complete.")
}

// monitorSceneStatus logs scene status updates
func monitorSceneStatus(orch *scene.Orchestrator) {
	for status := range orch.StatusChannel() {
		switch status.Status {
		case "started":
			fmt.Printf("Scene switched to: %s\n", status.Scene)
		case "error":
			fmt.Printf("Scene error (%s): %v\n", status.Scene, status.Error)
		case "stopped":
			fmt.Printf("Scene stopped: %s\n", status.Scene)
		}
	}
}
