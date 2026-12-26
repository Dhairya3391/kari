package capjs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"kari/internal/config"
	"kari/internal/logging"
	"kari/internal/provider"
)

// Solver mints and caches cap.js passes for one website's cap gate. It is safe
// for concurrent use; concurrent callers share one pass or one in-flight solve.
type Solver struct {
	httpClient *http.Client
	apiBase    string
	capKey     string
	origin     string
	referer    string
	wasmURL    string
	timeout    time.Duration

	// capMu serializes pass minting: a solve takes seconds, so concurrent
	// resolves must share one in-flight solve instead of racing challenges.
	capMu     sync.Mutex
	pass      string
	passUntil time.Time

	wasmMu     sync.Mutex
	hashwxWASM []byte
}

// New constructs a Solver for the cap gate at apiBase, keyed by capKey. origin
// and referer are the browser headers the site's cap requests carry, and
// wasmURL is the hashwx proof-of-work module the site loads. timeout bounds one
// full pass solve.
func New(httpClient *http.Client, apiBase, capKey, origin, referer, wasmURL string, timeout time.Duration) (*Solver, error) {
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	capKey = strings.TrimSpace(capKey)
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	referer = strings.TrimSpace(referer)
	wasmURL = strings.TrimSpace(wasmURL)
	if httpClient == nil || apiBase == "" || capKey == "" || origin == "" || referer == "" || wasmURL == "" {
		return nil, fmt.Errorf("capjs: HTTP client, API base, cap key, origin, referer, and WASM URL are required")
	}
	if timeout <= 0 {
		timeout = 21 * time.Second
	}
	return &Solver{
		httpClient: httpClient,
		apiBase:    apiBase,
		capKey:     capKey,
		origin:     origin,
		referer:    referer,
		wasmURL:    wasmURL,
		timeout:    timeout,
	}, nil
}

// capChallenge is the POST /cap/{key}/challenge response: one token plus the
// format-2 challenge list (hashwx proofs and one instrumentation program).
type capChallenge struct {
	Token      string `json:"token"`
	Format     int    `json:"format"`
	Challenges []struct {
		Protocol string          `json:"protocol"`
		Payload  json.RawMessage `json:"payload"`
	} `json:"challenges"`
}

// hashwxPayload is one hashwx proof-of-work challenge.
type hashwxPayload struct {
	C string `json:"c"`
	D int64  `json:"d"`
	N int64  `json:"n"`
}

// instrumentationPayload carries the browser-fingerprint program blob.
type instrumentationPayload struct {
	Blob string `json:"blob"`
}

// capPassTTLBuffer refreshes a pass this long before its declared expiry so
// an in-flight resolve never races the deadline.
const capPassTTLBuffer = time.Minute

// Pass returns a valid cap pass, minting one when the cached pass is
// missing or near expiry. The mutex serializes solves so concurrent
// resolves share one challenge round-trip.
func (c *Solver) Pass(ctx context.Context) (string, error) {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if c.pass != "" && time.Until(c.passUntil) > capPassTTLBuffer {
		return c.pass, nil
	}
	pass, ttl, err := c.solvePass(ctx)
	if err != nil {
		return "", err
	}
	c.pass = pass
	c.passUntil = time.Now().Add(ttl)
	return pass, nil
}

// Invalidate drops the cached pass after the API rejects it.
func (c *Solver) Invalidate() {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	c.pass = ""
	c.passUntil = time.Time{}
}

// InvalidateIf drops the cached pass only when it still equals rejected, so a
// concurrent caller that already minted a fresh pass keeps it.
func (c *Solver) InvalidateIf(rejected string) {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if c.pass != rejected {
		return
	}
	c.pass = ""
	c.passUntil = time.Time{}
}

// solvePass runs one full cap.js round: challenge, proof-of-work solutions,
// redeem, then pass exchange.
func (c *Solver) solvePass(ctx context.Context) (string, time.Duration, error) {
	solveCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	challenge, err := c.fetchChallenge(solveCtx)
	if err != nil {
		return "", 0, err
	}
	solutions, err := c.solveChallenges(solveCtx, challenge)
	if err != nil {
		return "", 0, err
	}
	redeemToken, err := c.redeem(solveCtx, challenge.Token, solutions)
	if err != nil {
		return "", 0, err
	}
	return c.exchangePass(solveCtx, redeemToken)
}

// fetchChallenge asks the cap gate for one format-2 challenge set.
func (c *Solver) fetchChallenge(ctx context.Context) (capChallenge, error) {
	target := c.apiBase + "/cap/" + c.capKey + "/challenge"
	body, err := c.postCapJSON(ctx, target, map[string]any{})
	if err != nil {
		return capChallenge{}, fmt.Errorf("capjs cap challenge: %w", err)
	}
	var challenge capChallenge
	if err := json.Unmarshal(body, &challenge); err != nil {
		return capChallenge{}, fmt.Errorf("capjs cap challenge decode: %w", err)
	}
	if challenge.Token == "" || challenge.Format != 2 || len(challenge.Challenges) == 0 {
		return capChallenge{}, fmt.Errorf("capjs cap challenge: %w", provider.ErrUpstreamChanged)
	}
	return challenge, nil
}

// solveChallenges answers every challenge in order: hashwx nonces from the
// WASM solver, the instrumentation entry from the fabricated fingerprint.
func (c *Solver) solveChallenges(ctx context.Context, challenge capChallenge) ([]map[string]any, error) {
	solutions := make([]map[string]any, len(challenge.Challenges))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i, entry := range challenge.Challenges {
		wg.Add(1)
		go func(i int, entry struct {
			Protocol string          `json:"protocol"`
			Payload  json.RawMessage `json:"payload"`
		}) {
			defer wg.Done()
			solution, err := c.solveOne(ctx, entry.Protocol, entry.Payload)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			solutions[i] = solution
		}(i, entry)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return solutions, nil
}

// solveOne answers a single challenge entry.
func (c *Solver) solveOne(ctx context.Context, protocol string, payload json.RawMessage) (map[string]any, error) {
	switch protocol {
	case "hashwx":
		var p hashwxPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, fmt.Errorf("capjs hashwx decode: %w", err)
		}
		nonce, err := c.solveHashwx(ctx, p)
		if err != nil {
			return nil, err
		}
		return map[string]any{"nonce": nonce}, nil
	case "instrumentation":
		var p instrumentationPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, fmt.Errorf("capjs instrumentation decode: %w", err)
		}
		instr, err := solveInstrumentation(p.Blob)
		if err != nil {
			return nil, err
		}
		return map[string]any{"instr": instr}, nil
	default:
		return nil, fmt.Errorf("capjs cap challenge protocol %q: %w", protocol, provider.ErrUpstreamChanged)
	}
}

// redeem submits the solutions and returns the short-lived redeem token.
func (c *Solver) redeem(ctx context.Context, token string, solutions []map[string]any) (string, error) {
	target := c.apiBase + "/cap/" + c.capKey + "/redeem"
	body, err := c.postCapJSON(ctx, target, map[string]any{"token": token, "solutions": solutions})
	if err != nil {
		return "", fmt.Errorf("capjs cap redeem: %w", err)
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("capjs cap redeem decode: %w", err)
	}
	if resp.Token == "" {
		return "", fmt.Errorf("capjs cap redeem: %w", provider.ErrUpstreamChanged)
	}
	return resp.Token, nil
}

// exchangePass trades a redeem token for the x-cap-pass header value.
func (c *Solver) exchangePass(ctx context.Context, redeemToken string) (string, time.Duration, error) {
	body, err := c.postCapJSON(ctx, c.apiBase+"/cap/pass", map[string]any{"token": redeemToken})
	if err != nil {
		return "", 0, fmt.Errorf("capjs cap pass: %w", err)
	}
	var resp struct {
		Pass string `json:"pass"`
		TTL  int64  `json:"ttl"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", 0, fmt.Errorf("capjs cap pass decode: %w", err)
	}
	if resp.Pass == "" {
		return "", 0, fmt.Errorf("capjs cap pass: %w", provider.ErrUpstreamChanged)
	}
	ttl := time.Duration(resp.TTL) * time.Second
	if ttl <= 0 {
		ttl = 25 * time.Minute
	}
	return resp.Pass, ttl, nil
}

// postCapJSON POSTs one JSON body to the cap gate with browser headers.
func (c *Solver) postCapJSON(ctx context.Context, target string, payload any) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("capjs cap request: %w", err)
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.origin)
	req.Header.Set("Referer", c.referer)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("capjs cap request %s: %w", target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("capjs cap read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}
	return body, nil
}

// hashwxWASMBytes fetches and caches the hashwx solver module from the
// player origin, exactly where the embed page loads it.
func (c *Solver) hashwxWASMBytes(ctx context.Context) ([]byte, error) {
	c.wasmMu.Lock()
	cached := c.hashwxWASM
	c.wasmMu.Unlock()
	if len(cached) > 0 {
		return cached, nil
	}
	target := c.wasmURL
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("capjs hashwx request: %w", err)
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("capjs hashwx fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("capjs hashwx read: %w", err)
	}
	c.wasmMu.Lock()
	c.hashwxWASM = body
	c.wasmMu.Unlock()
	return body, nil
}

// solveHashwx brute-forces one hashwx challenge: for each batch, the seed is
// SHA-256(challenge bytes || little-endian batch counter), a per-batch WASM
// module is generated from that seed, and nonces are executed until the
// 64-bit result lands at or below (2^64-1)/d. This mirrors the player's
// worker solver, including its compiled-module execution path.
func (c *Solver) solveHashwx(ctx context.Context, p hashwxPayload) (string, error) {
	if p.D <= 0 || p.N <= 0 {
		return "", fmt.Errorf("capjs hashwx malformed challenge: %w", provider.ErrUpstreamChanged)
	}
	challengeBytes, err := hex.DecodeString(strings.TrimSpace(p.C))
	if err != nil || len(challengeBytes) != 32 {
		return "", fmt.Errorf("capjs hashwx malformed challenge: %w", provider.ErrUpstreamChanged)
	}
	wasmBytes, err := c.hashwxWASMBytes(ctx)
	if err != nil {
		return "", err
	}

	runtime := wazero.NewRuntime(ctx)
	defer runtime.Close(ctx)
	module, err := runtime.CompileModule(ctx, wasmBytes)
	if err != nil {
		return "", fmt.Errorf("capjs hashwx compile: %w", err)
	}
	inst, err := runtime.InstantiateModule(ctx, module, wazero.NewModuleConfig())
	if err != nil {
		return "", fmt.Errorf("capjs hashwx instantiate: %w", err)
	}
	defer inst.Close(ctx)
	if initFn := inst.ExportedFunction("_initialize"); initFn != nil {
		if _, err := initFn.Call(ctx); err != nil {
			return "", fmt.Errorf("capjs hashwx init: %w", err)
		}
	}
	call := func(name string, args ...uint64) ([]uint64, error) {
		fn := inst.ExportedFunction(name)
		if fn == nil {
			return nil, fmt.Errorf("capjs hashwx missing export %s: %w", name, provider.ErrUpstreamChanged)
		}
		return fn.Call(ctx, args...)
	}
	allocRes, err := call("hashwx_alloc", 1)
	if err != nil {
		return "", fmt.Errorf("capjs hashwx alloc: %w", err)
	}
	hashwxCtx := allocRes[0]
	seedRes, err := call("hashwx_seed", hashwxCtx)
	if err != nil {
		return "", fmt.Errorf("capjs hashwx seed: %w", err)
	}
	seedPtr := uint32(seedRes[0])
	regRes, err := call("hashwx_registers", hashwxCtx)
	if err != nil {
		return "", fmt.Errorf("capjs hashwx registers: %w", err)
	}
	registersPtr := uint64(uint32(regRes[0]))
	memRes, err := call("hashwx_memory", hashwxCtx)
	if err != nil {
		return "", fmt.Errorf("capjs hashwx memory: %w", err)
	}
	memPtr := uint64(uint32(memRes[0]))

	limit := (^uint64(0)) / uint64(p.D)
	rangeSize := uint64(p.N)
	seedInput := make([]byte, 40)
	copy(seedInput, challengeBytes)
	for batch := uint64(0); ; batch++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		binary.LittleEndian.PutUint64(seedInput[32:], batch)
		digest := sha256.Sum256(seedInput)
		if !inst.Memory().Write(seedPtr, digest[:]) {
			return "", fmt.Errorf("capjs hashwx seed write: %w", provider.ErrUpstreamChanged)
		}
		if _, err := call("hashwx_make", hashwxCtx, uint64(seedPtr)); err != nil {
			return "", fmt.Errorf("capjs hashwx make: %w", err)
		}
		subExec, subInst, err := c.instantiateHashwxBatch(ctx, runtime, inst, hashwxCtx)
		if err != nil {
			return "", err
		}
		found := ""
		base := batch * rangeSize
		for i := uint64(0); i < rangeSize; i++ {
			nonce := base + i
			if _, err := call("hashwx_exec_begin", hashwxCtx, nonce); err != nil {
				subInst.Close(ctx)
				return "", fmt.Errorf("capjs hashwx exec begin: %w", err)
			}
			if _, err := subExec.Call(ctx, registersPtr, memPtr); err != nil {
				subInst.Close(ctx)
				return "", fmt.Errorf("capjs hashwx exec: %w", err)
			}
			out, err := call("hashwx_exec_final", hashwxCtx)
			if err != nil {
				subInst.Close(ctx)
				return "", fmt.Errorf("capjs hashwx exec final: %w", err)
			}
			if out[0] <= limit {
				found = strconv.FormatUint(nonce, 10)
				break
			}
			if i%8192 == 8191 {
				if err := ctx.Err(); err != nil {
					subInst.Close(ctx)
					return "", err
				}
			}
		}
		subInst.Close(ctx)
		if found != "" {
			logging.Debug("hashwx solved", "component", "capjs", "hashes", found)
			return found, nil
		}
	}
}

// instantiateHashwxBatch builds the per-batch generated module and binds its
// env.memory import to the parent instance's memory, mirroring the browser
// worker's shared-memory instantiation.
func (c *Solver) instantiateHashwxBatch(ctx context.Context, runtime wazero.Runtime, inst api.Module, hashwxCtx uint64) (api.Function, api.Module, error) {
	call := func(name string, args ...uint64) ([]uint64, error) {
		fn := inst.ExportedFunction(name)
		if fn == nil {
			return nil, fmt.Errorf("capjs hashwx missing export %s: %w", name, provider.ErrUpstreamChanged)
		}
		return fn.Call(ctx, args...)
	}
	modulePtrRes, err := call("hashwx_module", hashwxCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("capjs hashwx module: %w", err)
	}
	moduleSizeRes, err := call("hashwx_module_size", hashwxCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("capjs hashwx module size: %w", err)
	}
	moduleBytes, ok := inst.Memory().Read(uint32(modulePtrRes[0]), uint32(moduleSizeRes[0]))
	if !ok {
		return nil, nil, fmt.Errorf("capjs hashwx module read: %w", provider.ErrUpstreamChanged)
	}
	subModule, err := runtime.CompileModule(ctx, moduleBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("capjs hashwx batch compile: %w", err)
	}
	subCtx := experimental.WithImportResolver(ctx, func(name string) api.Module {
		if name == "env" {
			return inst
		}
		return nil
	})
	subInst, err := runtime.InstantiateModule(subCtx, subModule, wazero.NewModuleConfig())
	if err != nil {
		return nil, nil, fmt.Errorf("capjs hashwx batch instantiate: %w", err)
	}
	execFn := subInst.ExportedFunction("exec")
	if execFn == nil {
		subInst.Close(ctx)
		return nil, nil, fmt.Errorf("capjs hashwx batch exec export: %w", provider.ErrUpstreamChanged)
	}
	return execFn, subInst, nil
}
