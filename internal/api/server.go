package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"growcast/internal/camera"
	"growcast/internal/scene"
	"growcast/internal/types"
)

// Server represents the control API server
type Server struct {
	config        *types.APIConfig
	router        *chi.Mux
	orchestrator  *scene.Orchestrator
	cameraManager *camera.Manager
	server        *http.Server
}

// NewServer creates a new API server
func NewServer(
	config *types.APIConfig,
	orchestrator *scene.Orchestrator,
	cameraManager *camera.Manager,
) *Server {
	s := &Server{
		config:        config,
		router:        chi.NewRouter(),
		orchestrator:  orchestrator,
		cameraManager: cameraManager,
	}

	s.setupRoutes()
	return s
}

// requireAPIKey is a middleware that enforces X-API-Key authentication on all
// routes except GET /health. It is only installed when api_key is configured.
func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-API-Key") != s.config.APIKey {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setupRoutes configures all API endpoints
func (s *Server) setupRoutes() {
	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)

	if s.config.APIKey != "" {
		s.router.Use(s.requireAPIKey)
	}

	// Health check
	s.router.Get("/health", s.handleHealth)

	// Status endpoints
	s.router.Get("/status", s.handleStatus)
	s.router.Get("/scene/current", s.handleGetCurrentScene)
	s.router.Get("/cameras", s.handleListCameras)
	s.router.Get("/cameras/{id}", s.handleGetCamera)

	// Control endpoints
	s.router.Post("/scene/{id}/start", s.handleStartScene)
	s.router.Post("/camera/{id}/restart", s.handleRestartCamera)

	// Info endpoints
	s.router.Get("/info", s.handleInfo)
}

// Start starts the API server
func (s *Server) Start() error {
	addr := fmt.Sprintf("%s:%d", s.config.Host, s.config.Port)
	s.server = &http.Server{
		Addr:         addr,
		Handler:      s.router,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	fmt.Printf("Starting API server on %s\n", addr)
	return s.server.ListenAndServe()
}

// Stop stops the API server
func (s *Server) Stop() error {
	if s.server != nil {
		return s.server.Close()
	}
	return nil
}

// Handlers

// handleHealth is the health check endpoint
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleStatus returns the current streaming status
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	status := map[string]interface{}{
		"timestamp": time.Now(),
		"scene":     s.orchestrator.GetCurrentScene(),
		"cameras":   s.cameraManager.GetAllCameras(),
	}

	json.NewEncoder(w).Encode(status)
}

// handleGetCurrentScene returns the current scene
func (s *Server) handleGetCurrentScene(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	scene := s.orchestrator.GetCurrentScene()
	json.NewEncoder(w).Encode(map[string]string{"scene": scene})
}

// handleListCameras returns all cameras
func (s *Server) handleListCameras(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	cameras := s.cameraManager.GetAllCameras()
	json.NewEncoder(w).Encode(cameras)
}

// handleGetCamera returns a specific camera
func (s *Server) handleGetCamera(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	camID := chi.URLParam(r, "id")
	cam, err := s.cameraManager.GetCamera(camID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(cam)
}

// handleStartScene starts a specific scene
func (s *Server) handleStartScene(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	sceneID := chi.URLParam(r, "id")
	if err := s.orchestrator.StartScene(r.Context(), sceneID); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "started", "scene": sceneID})
}

// handleRestartCamera restarts a camera stream
func (s *Server) handleRestartCamera(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	camID := chi.URLParam(r, "id")
	cam, err := s.cameraManager.GetCamera(camID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Restart the camera by restarting the current scene
	currentScene := s.orchestrator.GetCurrentScene()
	if err := s.orchestrator.StartScene(r.Context(), currentScene); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"status": "restarted", "camera": cam.Name})
}

// handleInfo returns application info
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	info := map[string]interface{}{
		"app":     "growcast",
		"version": "0.1.0",
		"cameras": len(s.cameraManager.GetAllCameras()),
	}

	json.NewEncoder(w).Encode(info)
}
