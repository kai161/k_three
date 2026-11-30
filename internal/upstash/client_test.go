package upstash

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestClientEval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/redis" {
			t.Errorf("path = %q, want /redis", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("missing bearer token")
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", r.Header.Get("Content-Type"))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var command []any
		if err := json.Unmarshal(body, &command); err != nil {
			t.Errorf("decode command: %v", err)
		}
		want := []any{"EVAL", "return 1", float64(1), "key", "argument", float64(2)}
		if !reflect.DeepEqual(command, want) {
			t.Errorf("command = %#v, want %#v", command, want)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 1})
	}))
	defer server.Close()

	client := New(server.URL+"/redis/", "secret", server.Client())
	got, err := client.Eval(context.Background(), "return 1", []string{"key"}, "argument", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("Eval() = %d, want 1", got)
	}
}

func TestClientEvalAcceptsIntegerResultTypes(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "JSON number", body: `{"result":1}`},
		{name: "decimal string", body: `{"result":"1"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			client := New(server.URL, "secret", server.Client())
			got, err := client.Eval(context.Background(), "return 1", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got != 1 {
				t.Fatalf("Eval() = %d, want 1", got)
			}
		})
	}
}

func TestClientEvalErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "non-2xx status", status: http.StatusTooManyRequests, body: `{"result":1}`},
		{name: "Upstash error", status: http.StatusOK, body: `{"error":"denied"}`},
		{name: "invalid JSON", status: http.StatusOK, body: `{`},
		{name: "fractional number", status: http.StatusOK, body: `{"result":1.5}`},
		{name: "fractional string", status: http.StatusOK, body: `{"result":"1.5"}`},
		{name: "boolean result", status: http.StatusOK, body: `{"result":true}`},
		{name: "object result", status: http.StatusOK, body: `{"result":{}}`},
		{name: "missing result", status: http.StatusOK, body: `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			client := New(server.URL, "secret", server.Client())
			if _, err := client.Eval(context.Background(), "return 1", nil); err == nil {
				t.Fatal("Eval() error = nil, want error")
			} else if strings.Contains(err.Error(), "secret") {
				t.Fatalf("Eval() error contains token: %v", err)
			}
		})
	}
}

func TestClientPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command []any
		if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
			t.Errorf("decode command: %v", err)
		}
		if want := []any{"PING"}; !reflect.DeepEqual(command, want) {
			t.Errorf("command = %#v, want %#v", command, want)
		}
		_, _ = io.WriteString(w, `{"result":"PONG"}`)
	}))
	defer server.Close()

	client := New(server.URL, "secret", server.Client())
	if err := client.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestClientPingRejectsUnexpectedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"result":"NO"}`)
	}))
	defer server.Close()

	client := New(server.URL, "secret", server.Client())
	if err := client.Ping(context.Background()); err == nil {
		t.Fatal("Ping() error = nil, want error")
	}
}

func TestNewUsesDefaultHTTPClient(t *testing.T) {
	client := New("https://example.com/redis///", "secret", nil)
	if client.baseURL != "https://example.com/redis" {
		t.Fatalf("baseURL = %q, want trimmed root URL", client.baseURL)
	}
	if client.http == nil {
		t.Fatal("http client is nil")
	}
	if client.http.Timeout != 5*time.Second {
		t.Fatalf("timeout = %v, want 5s", client.http.Timeout)
	}
}

func TestClientRejectsLargeResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"result":1}`+strings.Repeat(" ", 1<<20))
	}))
	defer server.Close()

	client := New(server.URL, "secret", server.Client())
	_, err := client.Eval(context.Background(), "return 1", nil)
	if err == nil {
		t.Fatal("Eval() error = nil, want response size error")
	}
	if !strings.Contains(err.Error(), "response too large") {
		t.Fatalf("Eval() error = %q, want response too large", err)
	}
}

func TestClientNetworkErrorsDoNotExposeToken(t *testing.T) {
	const token = "super-secret-token"

	t.Run("client timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		}))
		defer server.Close()

		client := New(server.URL, token, &http.Client{Timeout: 20 * time.Millisecond})
		err := client.Ping(context.Background())
		if err == nil {
			t.Fatal("Ping() error = nil, want timeout")
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("Ping() error contains token: %v", err)
		}
	})

	t.Run("server unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		baseURL := server.URL
		server.Close()

		client := New(baseURL, token, &http.Client{Timeout: time.Second})
		err := client.Ping(context.Background())
		if err == nil {
			t.Fatal("Ping() error = nil, want connection error")
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("Ping() error contains token: %v", err)
		}
	})
}
