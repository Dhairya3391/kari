package aphrodite

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"kari/internal/provider"
	"kari/internal/provider/aphrodite/aphroditetest"
)

func TestLeadingZeroBits(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		want int
	}{
		{name: "all zero", in: []byte{0x00, 0x00}, want: 16},
		{name: "high bit", in: []byte{0x80}, want: 0},
		{name: "low bit", in: []byte{0x01}, want: 7},
		{name: "zero byte then bit", in: []byte{0x00, 0x08}, want: 12},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := leadingZeroBits(tt.in); got != tt.want {
				t.Fatalf("leadingZeroBits(%x) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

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

// TestSolveMatchesCapturedProof locks the seed || little-endian nonce layout
// against a nonce captured from the site's worker.
func TestSolveMatchesCapturedProof(t *testing.T) {
	seed := []byte{
		0xb0, 0x16, 0x77, 0x5b, 0xde, 0xa5, 0xa4, 0xe9,
		0x65, 0xf5, 0xa9, 0xb2, 0xf1, 0x16, 0x7d, 0x2c,
	}
	buf := make([]byte, len(seed)+8)
	copy(buf, seed)
	binary.LittleEndian.PutUint64(buf[len(seed):], 60890)
	sum := sha256.Sum256(buf)
	if got := leadingZeroBits(sum[:]); got < 20 {
		t.Fatalf("captured nonce has %d leading zero bits, want at least 20", got)
	}

	nonce, _, err := solve(context.Background(), "b016775bdea5a4e965f5a9b2f1167d2c", 12)
	if err != nil {
		t.Fatalf("solve: %v", err)
	}
	binary.LittleEndian.PutUint64(buf[len(seed):], nonce)
	sum = sha256.Sum256(buf)
	if got := leadingZeroBits(sum[:]); got < 12 {
		t.Fatalf("solver returned nonce %d with only %d leading zero bits", nonce, got)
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

func TestGateRejectsMalformedChallenge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"diff":8,"exp":1,"mode":1,"seed":"00","tok":"t"}`))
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
		t.Fatalf("malformed challenge error = %v, want ErrUpstreamChanged", err)
	}
}
