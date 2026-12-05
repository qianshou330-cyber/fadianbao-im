package wukong

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Messenger abstracts WuKongIM v3 HTTP management calls so handlers can be tested offline.
type Messenger interface {
	Ready(ctx context.Context) error
	RegisterUserToken(ctx context.Context, uid, token string, deviceFlag, deviceLevel uint8) error
	UpsertChannel(ctx context.Context, channelID string, channelType uint8, subscribers []string) error
	AddSubscribers(ctx context.Context, channelID string, channelType uint8, subscribers []string) error
	SendMessage(ctx context.Context, fromUID, channelID string, channelType uint8, payloadJSON []byte) error
}

type Client struct {
	baseURL    string
	httpClient *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 8 * time.Second,
		},
	}
}

func (c *Client) Ready(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("wukongim not ready: status=%d body=%s", resp.StatusCode, string(body))
	}
	return nil
}

func (c *Client) RegisterUserToken(ctx context.Context, uid, token string, deviceFlag, deviceLevel uint8) error {
	body := map[string]any{
		"uid":          uid,
		"token":        token,
		"device_flag":  deviceFlag,
		"device_level": deviceLevel,
	}
	return c.postJSON(ctx, "/user/token", body)
}

func (c *Client) UpsertChannel(ctx context.Context, channelID string, channelType uint8, subscribers []string) error {
	body := map[string]any{
		"channel_id":   channelID,
		"channel_type": channelType,
		"subscribers":  subscribers,
	}
	return c.postJSON(ctx, "/channel", body)
}

func (c *Client) AddSubscribers(ctx context.Context, channelID string, channelType uint8, subscribers []string) error {
	body := map[string]any{
		"channel_id":   channelID,
		"channel_type": channelType,
		"subscribers":  subscribers,
		"reset":        0,
	}
	return c.postJSON(ctx, "/channel/subscriber_add", body)
}

func (c *Client) SendMessage(ctx context.Context, fromUID, channelID string, channelType uint8, payloadJSON []byte) error {
	encoded := base64.StdEncoding.EncodeToString(payloadJSON)
	body := map[string]any{
		"header": map[string]any{
			"no_persist": 0,
			"red_dot":    1,
			"sync_once":  0,
		},
		"from_uid":     fromUID,
		"channel_id":   channelID,
		"channel_type": channelType,
		"payload":      encoded,
	}
	return c.postJSON(ctx, "/message/send", body)
}

func (c *Client) postJSON(ctx context.Context, path string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("wukongim %s failed: status=%d body=%s", path, resp.StatusCode, string(raw))
	}
	return nil
}
