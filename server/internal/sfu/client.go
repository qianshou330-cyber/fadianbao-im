package sfu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	defaultClientControlTimeout = 5 * time.Second
	defaultClientHealthTimeout  = 2 * time.Second
)

// Client is the loopback HTTP/JSON client used by fadianbao-server to orchestrate fadianbao-sfu.
type Client struct {
	baseURL      string
	sharedSecret string
	controlHTTP  *http.Client
	healthHTTP   *http.Client
}

// NewClient creates an SFU loopback control client.
// If both controlURL and sharedSecret are empty, the returned client has Enabled() == false.
// If sharedSecret is non-empty and controlURL is empty, DefaultControlURL (http://127.0.0.1:18811) is used.
func NewClient(controlURL, sharedSecret string) *Client {
	u := strings.TrimRight(strings.TrimSpace(controlURL), "/")
	sec := strings.TrimSpace(sharedSecret)
	if u == "" && sec != "" {
		u = DefaultControlURL
	}
	return &Client{
		baseURL:      u,
		sharedSecret: sec,
		controlHTTP: &http.Client{
			Timeout: defaultClientControlTimeout,
		},
		healthHTTP: &http.Client{
			Timeout: defaultClientHealthTimeout,
		},
	}
}

// NewClientFromEnv constructs a Client from SFU_CONTROL_URL and SFU_SHARED_SECRET environment variables.
func NewClientFromEnv() *Client {
	return NewClient(os.Getenv("SFU_CONTROL_URL"), os.Getenv("SFU_SHARED_SECRET"))
}

// Enabled reports whether this SFU client is configured with a control endpoint.
func (c *Client) Enabled() bool {
	return c != nil && c.baseURL != ""
}

// BaseURL returns the configured loopback control URL.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// SharedSecret returns the configured shared secret for internal control/webhook authentication.
func (c *Client) SharedSecret() string {
	if c == nil {
		return ""
	}
	return c.sharedSecret
}

// Health calls GET /healthz with a 2-second timeout.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var out HealthResponse
	if err := c.doJSON(ctx, c.healthHTTP, http.MethodGet, "/healthz", nil, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateRoom calls POST /internal/rooms.
func (c *Client) CreateRoom(ctx context.Context, req CreateRoomRequest) (*RoomState, error) {
	var out RoomState
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, "/internal/rooms", req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetRoom calls GET /internal/rooms/{roomId}.
func (c *Client) GetRoom(ctx context.Context, roomID string) (*RoomState, error) {
	var out RoomState
	path := "/internal/rooms/" + url.PathEscape(roomID)
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodGet, path, nil, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteRoom calls DELETE /internal/rooms/{roomId}.
func (c *Client) DeleteRoom(ctx context.Context, roomID string) (*DeleteRoomResponse, error) {
	var out DeleteRoomResponse
	path := "/internal/rooms/" + url.PathEscape(roomID)
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodDelete, path, nil, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// JoinTelegramPeer calls POST /internal/rooms/{roomId}/join-tg.
func (c *Client) JoinTelegramPeer(ctx context.Context, roomID string, req JoinTelegramPeerRequest) (*JoinTelegramPeerResponse, error) {
	var out JoinTelegramPeerResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/join-tg"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// JoinSDPPeer calls POST /internal/rooms/{roomId}/join-sdp.
func (c *Client) JoinSDPPeer(ctx context.Context, roomID string, req JoinSDPPeerRequest) (*JoinSDPPeerResponse, error) {
	var out JoinSDPPeerResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/join-sdp"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// RenegotiateSDPPeer calls POST /internal/rooms/{roomId}/renegotiate.
func (c *Client) RenegotiateSDPPeer(ctx context.Context, roomID string, req RenegotiateSDPPeerRequest) (*RenegotiateSDPPeerResponse, error) {
	var out RenegotiateSDPPeerResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/renegotiate"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// LeavePeer calls POST /internal/rooms/{roomId}/leave.
func (c *Client) LeavePeer(ctx context.Context, roomID string, req LeavePeerRequest) (*LeavePeerResponse, error) {
	var out LeavePeerResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/leave"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetPeerMute calls POST /internal/rooms/{roomId}/mute.
func (c *Client) SetPeerMute(ctx context.Context, roomID string, req SetPeerMuteRequest) (*SetPeerMuteResponse, error) {
	var out SetPeerMuteResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/mute"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePeerMedia calls POST /internal/rooms/{roomId}/media.
func (c *Client) UpdatePeerMedia(ctx context.Context, roomID string, req UpdatePeerMediaRequest) (*UpdatePeerMediaResponse, error) {
	var out UpdatePeerMediaResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/media"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// JoinPresentation calls POST /internal/rooms/{roomId}/presentation.
func (c *Client) JoinPresentation(ctx context.Context, roomID string, req JoinPresentationRequest) (*JoinPresentationResponse, error) {
	var out JoinPresentationResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/presentation"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodPost, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// LeavePresentation calls DELETE /internal/rooms/{roomId}/presentation.
func (c *Client) LeavePresentation(ctx context.Context, roomID string, req LeavePresentationRequest) (*LeavePresentationResponse, error) {
	var out LeavePresentationResponse
	path := "/internal/rooms/" + url.PathEscape(roomID) + "/presentation"
	if err := c.doJSON(ctx, c.controlHTTP, http.MethodDelete, path, req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) doJSON(ctx context.Context, hc *http.Client, method, path string, body any, out any, withSecret bool) error {
	if !c.Enabled() {
		return wrapSFUError(ErrEngineClosed, "sfu client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("sfu client marshal request: %w", err)
		}
		reqBody = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("sfu client build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withSecret && c.sharedSecret != "" {
		req.Header.Set(HeaderSFUSecret, c.sharedSecret)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("sfu client %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxControlBodyBytes))
	if err != nil {
		return fmt.Errorf("sfu client read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if json.Unmarshal(respBytes, &errResp) == nil && errResp.Code != "" {
			return &SFUError{
				Code:       errResp.Code,
				StatusCode: resp.StatusCode,
				Message:    errResp.Error,
			}
		}
		return &SFUError{
			Code:       ErrCodeInternal,
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(respBytes)),
		}
	}

	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("sfu client decode response: %w", err)
		}
	}
	return nil
}
