package aphrodite

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"kari/internal/provider"
	"kari/internal/provider/aphrodite/aphroditetest"
)

func TestNewGateValidatesDependencies(t *testing.T) {
	client := &http.Client{}
	if _, err := NewGate(nil, "https://cdn.hls.lol", "https://vidora.ac/"); err == nil {
		t.Fatal("nil HTTP client must error")
	}
	if _, err := NewGate(client, "not-a-url", "https://vidora.ac/"); err == nil {
		t.Fatal("invalid base URL must error")
	}
	if _, err := NewGate(client, "https://cdn.hls.lol", ""); err == nil {
		t.Fatal("empty referer must error")
	}
}

func TestGateGetJSONCachesSession(t *testing.T) {
	var contentCalls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"found":true,"title":"Fixture","url":"https://cdn.example/master.m3u8","type":"hls"}`))
	})
	gate := aphroditetest.New(t, next)
	server := httptest.NewServer(gate)
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://vidora.ac/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	for _, path := range []string{"/content/movie/1", "/content/movie/2"} {
		var payload struct {
			Found bool   `json:"found"`
			Title string `json:"title"`
		}
		if err := client.GetJSON(context.Background(), path, &payload); err != nil {
			t.Fatalf("GetJSON(%s): %v", path, err)
		}
		if !payload.Found || payload.Title != "Fixture" {
			t.Fatalf("GetJSON(%s) decoded %+v", path, payload)
		}
	}
	if got := gate.Mints(); got != 1 {
		t.Fatalf("minted %d sessions, want 1", got)
	}
	if contentCalls.Load() != 2 {
		t.Fatalf("content calls = %d, want 2", contentCalls.Load())
	}
}

func TestGateRenewsOn401(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"found":true,"title":"Fixture","url":"https://cdn.example/master.m3u8","type":"hls"}`))
	})
	gate := aphroditetest.New(t, next)
	server := httptest.NewServer(gate)
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://vidora.ac/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	var payload struct {
		Found bool `json:"found"`
	}
	if err := client.GetJSON(context.Background(), "/content/movie/1", &payload); err != nil {
		t.Fatalf("first GetJSON: %v", err)
	}
	gate.RenewNext()
	if err := client.GetJSON(context.Background(), "/content/movie/1", &payload); err != nil {
		t.Fatalf("GetJSON after renew: %v", err)
	}
	if got := gate.Mints(); got != 2 {
		t.Fatalf("minted %d sessions, want 2", got)
	}
}

func TestGateConcurrentResolvesShareSession(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"found":true,"title":"Fixture","url":"https://cdn.example/master.m3u8","type":"hls"}`))
	})
	gate := aphroditetest.New(t, next)
	server := httptest.NewServer(gate)
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://vidora.ac/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var payload struct {
				Found bool `json:"found"`
			}
			errs <- client.GetJSON(context.Background(), "/content/movie/1", &payload)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent GetJSON: %v", err)
		}
	}
	if got := gate.Mints(); got != 1 {
		t.Fatalf("minted %d sessions, want 1", got)
	}
}

func TestGateMapsNotFound(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	gate := aphroditetest.New(t, next)
	server := httptest.NewServer(gate)
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://vidora.ac/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	var payload struct {
		Found bool `json:"found"`
	}
	if err := client.GetJSON(context.Background(), "/content/movie/404", &payload); !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("GetJSON 404 error = %v, want ErrNoSources", err)
	}
}

func TestGateRejectsForbiddenIndex(t *testing.T) {
	var contentCalls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/content/index" {
			http.Error(w, `{"code":"ts","error":"forbidden"}`, http.StatusForbidden)
			return
		}
		contentCalls.Add(1)
		http.NotFound(w, r)
	})
	server := httptest.NewServer(next)
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://catflix.mov/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	var payload struct {
		Found bool   `json:"found"`
		Title string `json:"title"`
	}
	err = client.GetJSON(context.Background(), "/content/movie/1", &payload)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Code != http.StatusForbidden {
		t.Fatalf("GetJSON error = %v, want HTTP 403", err)
	}
	if contentCalls.Load() != 0 {
		t.Fatalf("made %d unsigned content requests after forbidden index", contentCalls.Load())
	}
}

func TestGateRejectsMalformedIndex(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"d":"zz"}`))
	}))
	t.Cleanup(server.Close)

	client, err := NewGate(server.Client(), server.URL, "https://vidora.ac/")
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	var payload struct {
		Found bool `json:"found"`
	}
	if err := client.GetJSON(context.Background(), "/content/movie/1", &payload); !errors.Is(err, provider.ErrUpstreamChanged) {
		t.Fatalf("malformed index error = %v, want ErrUpstreamChanged", err)
	}
}
