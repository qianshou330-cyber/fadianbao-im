package sfu

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

const maxControlBodyBytes = 1 << 20 // 1 MiB cap for loopback signaling payloads

// HTTPServerConfig configures the loopback HTTP control plane server.
type HTTPServerConfig struct {
	// SharedSecret protects all /internal/* endpoints via constant-time X-SFU-Secret verification.
	// When empty, /internal/* fails closed (HTTP 401) unless AllowEmptySecretForTest is explicitly set.
	SharedSecret            string
	AllowEmptySecretForTest bool
}

// HTTPServer exposes the loopback JSON control API for fadianbao-server to orchestrate rooms and peers.
type HTTPServer struct {
	engine                  *Engine
	sharedSecret            string
	allowEmptySecretForTest bool
	router                  chi.Router
}

// NewHTTPServer builds the loopback HTTP router wrapping an SFU Engine.
func NewHTTPServer(engine *Engine, cfg HTTPServerConfig) *HTTPServer {
	s := &HTTPServer{
		engine:                  engine,
		sharedSecret:            cfg.SharedSecret,
		allowEmptySecretForTest: cfg.AllowEmptySecretForTest,
	}

	r := chi.NewRouter()

	// Health check is open on loopback for Docker/systemd/inspector probes.
	r.Get("/healthz", s.handleHealthz)

	// All room & media control endpoints require constant-time X-SFU-Secret verification.
	r.Route("/internal", func(ir chi.Router) {
		ir.Use(s.secretMiddleware)

		ir.Post("/rooms", s.handleCreateRoom)
		ir.Get("/rooms/{roomId}", s.handleGetRoom)
		ir.Delete("/rooms/{roomId}", s.handleDeleteRoom)

		ir.Post("/rooms/{roomId}/join-tg", s.handleJoinTelegramPeer)
		ir.Post("/rooms/{roomId}/join-sdp", s.handleJoinSDPPeer)
		ir.Post("/rooms/{roomId}/renegotiate", s.handleRenegotiateSDPPeer)
		ir.Post("/rooms/{roomId}/leave", s.handleLeavePeer)
		ir.Post("/rooms/{roomId}/mute", s.handleSetPeerMute)
		ir.Post("/rooms/{roomId}/media", s.handleUpdatePeerMedia)
		ir.Post("/rooms/{roomId}/presentation", s.handlePresentation)
		ir.Delete("/rooms/{roomId}/presentation", s.handleLeavePresentation)
	})

	s.router = r
	return s
}

// Handler returns the http.Handler for mounting on http.Server or httptest.NewServer.
func (s *HTTPServer) Handler() http.Handler {
	return s.router
}

func (s *HTTPServer) secretMiddleware(next http.Handler) http.Handler {
	expected := []byte(strings.TrimSpace(s.sharedSecret))
	allowEmpty := s.allowEmptySecretForTest
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(expected) == 0 {
			if !allowEmpty {
				writeSFUError(w, wrapSFUError(ErrUnauthorized, "missing %s configuration", HeaderSFUSecret))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		got := []byte(r.Header.Get(HeaderSFUSecret))
		if len(got) == 0 || subtle.ConstantTimeCompare(got, expected) != 1 {
			writeSFUError(w, wrapSFUError(ErrUnauthorized, "invalid or missing %s", HeaderSFUSecret))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *HTTPServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Health())
}

func (s *HTTPServer) handleCreateRoom(w http.ResponseWriter, r *http.Request) {
	var req CreateRoomRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	roomState, err := s.engine.CreateRoom(req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, roomState)
}

func (s *HTTPServer) handleGetRoom(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	roomState, err := s.engine.GetRoom(roomID)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, roomState)
}

func (s *HTTPServer) handleDeleteRoom(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	resp, err := s.engine.DeleteRoom(roomID)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleJoinTelegramPeer(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req JoinTelegramPeerRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.JoinTelegramPeer(r.Context(), roomID, req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleJoinSDPPeer(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req JoinSDPPeerRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.JoinSDPPeer(r.Context(), roomID, req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleRenegotiateSDPPeer(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req RenegotiateSDPPeerRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.RenegotiateSDPPeer(r.Context(), roomID, req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleLeavePeer(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req LeavePeerRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.LeavePeer(roomID, req.PeerID)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleSetPeerMute(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req SetPeerMuteRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.SetPeerMute(roomID, req.PeerID, req.Muted)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleUpdatePeerMedia(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req UpdatePeerMediaRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.UpdatePeerMedia(roomID, req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handlePresentation(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req JoinPresentationRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.JoinPresentation(r.Context(), roomID, req)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleLeavePresentation(w http.ResponseWriter, r *http.Request) {
	roomID := chi.URLParam(r, "roomId")
	var req LeavePresentationRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeSFUError(w, err)
		return
	}
	resp, err := s.engine.LeavePresentation(roomID, req.PeerID)
	if err != nil {
		writeSFUError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return wrapSFUError(ErrInvalidPayload, "empty request body")
	}
	limited := io.LimitReader(r.Body, maxControlBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return wrapSFUError(ErrInvalidPayload, "read request body failed: %v", err)
	}
	if len(raw) > maxControlBodyBytes {
		return wrapSFUError(ErrInvalidPayload, "request body exceeds %d bytes", maxControlBodyBytes)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return wrapSFUError(ErrInvalidPayload, "empty JSON body")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return wrapSFUError(ErrInvalidPayload, "invalid JSON: %v", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSFUError(w http.ResponseWriter, err error) {
	var sfuErr *SFUError
	if errors.As(err, &sfuErr) && sfuErr != nil {
		status := sfuErr.StatusCode
		if status == 0 {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, ErrorResponse{
			Code:  sfuErr.Code,
			Error: sfuErr.Message,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, ErrorResponse{
		Code:  ErrCodeInternal,
		Error: err.Error(),
	})
}
