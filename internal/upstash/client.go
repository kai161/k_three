package upstash

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxResponseSize = 1 << 20

// Client calls an Upstash Redis REST endpoint.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func New(baseURL, token string, client *http.Client) *Client {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: client}
}

func (c *Client) Eval(ctx context.Context, script string, keys []string, args ...any) (int64, error) {
	command := make([]any, 0, 3+len(keys)+len(args))
	command = append(command, "EVAL", script, len(keys))
	for _, key := range keys {
		command = append(command, key)
	}
	command = append(command, args...)

	result, err := c.do(ctx, command)
	if err != nil {
		return 0, err
	}
	return integerResult(result)
}

func (c *Client) Ping(ctx context.Context) error {
	result, err := c.do(ctx, []any{"PING"})
	if err != nil {
		return err
	}
	var pong string
	if err := json.Unmarshal(result, &pong); err != nil || pong != "PONG" {
		return errors.New("upstash: unexpected PING response")
	}
	return nil
}

func (c *Client) do(ctx context.Context, command []any) (json.RawMessage, error) {
	body, err := json.Marshal(command)
	if err != nil {
		return nil, errors.New("upstash: encode command failed")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("upstash: create request failed")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)

	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("upstash: request failed: %w", err)
	}
	defer response.Body.Close()

	body, err = io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if err != nil {
		return nil, errors.New("upstash: read response failed")
	}
	if len(body) > maxResponseSize {
		return nil, errors.New("upstash: response too large")
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("upstash: unexpected HTTP status %d", response.StatusCode)
	}

	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("upstash: invalid JSON response")
	}
	if envelope.Error != "" {
		return nil, errors.New("upstash: command failed")
	}
	return envelope.Result, nil
}

func integerResult(result json.RawMessage) (int64, error) {
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return 0, errors.New("upstash: result is not an integer")
	}

	var (
		result64 int64
		err      error
	)
	switch value := value.(type) {
	case json.Number:
		result64, err = value.Int64()
	case string:
		result64, err = strconv.ParseInt(value, 10, 64)
	default:
		return 0, errors.New("upstash: result is not an integer")
	}
	if err != nil {
		return 0, errors.New("upstash: result is not an integer")
	}
	return result64, nil
}
