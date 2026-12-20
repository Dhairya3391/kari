package videasy

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"kari/internal/config"
	"kari/internal/provider"
)

// solveInstrumentation decodes one cap.js instrumentation blob and returns
// the {i,state,d} payload the /cap/redeem endpoint expects. The blob is a
// randomized JS program; we execute only the deterministic DOM-mixing segment
// that produces the four state inputs, then compute the two checksums and the
// final state the same way the program does.
func solveInstrumentation(blob string) (map[string]any, error) {
	js, err := inflateInstrumentation(blob)
	if err != nil {
		return nil, err
	}
	table, err := parseStringTable(js)
	if err != nil {
		return nil, err
	}

	instrI, err := parseInstrI(js, table)
	if err != nil {
		return nil, err
	}

	nObj, err := evalDOMSegment(js, table)
	if err != nil {
		return nil, err
	}

	report := buildReport()
	dStr := canonicalJSON(report)

	state, err := computeState(js, table, nObj, dStr)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"i":     instrI,
		"state": state,
		"d":     dStr,
	}, nil
}

// inflateInstrumentation base64-decodes and raw-deflates the blob.
func inflateInstrumentation(blob string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(blob))
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(blob))
		if err != nil {
			return "", fmt.Errorf("videasy instrumentation decode: %w", err)
		}
	}
	r := flate.NewReader(bytes.NewReader(raw))
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, 2<<20))
	if err != nil {
		return "", fmt.Errorf("videasy instrumentation inflate: %w", err)
	}
	return string(out), nil
}

var (
	reTable      = regexp.MustCompile(`(?s)=\[(.*?)\];\(function\(\)`)
	reInstrI     = regexp.MustCompile(`\{i:(_T\w+)\[(\d+)\],state:`)
	reStateField = regexp.MustCompile(`\[_T\w+\[(\d+)\]\]=\(\(\w+\[_T\w+\[\d+\]\]\^(-?\d+)(?:\^(\w+))?\)&2147483647\)%9e5\+1e5`)
	reSeed       = regexp.MustCompile(`var \w+=\w+\(\w+\),\w+=\w+\(\w+,\((-?\d+)\^\w+\((.*?)\)\)>>>0\),\w+=\w+\(\w+,\((-?\d+)\^\w+\((.*?)\)\)>>>0\)`)
	reChecksum   = regexp.MustCompile(`(?s)(\w+)=\w+\(\w+,\((-?\d+)\^\w+\((.*?),\s*(-?\d+)\)\)>>>0\)`)
	reNavField   = regexp.MustCompile(`\w+\[_T\w+\[(\d+)\]\]`)
	reSep        = regexp.MustCompile(`\+_T\w+\[(\d+)\]\+`)
	reSegStart   = regexp.MustCompile(`var (\w+)=(-?\d+),(\w+)=(-?\d+),(\w+)=(-?\d+),(\w+)=(-?\d+);function \w+\(`)
)

// parseStringTable extracts the obfuscated string table T.
func parseStringTable(js string) ([]string, error) {
	m := reTable.FindStringSubmatch(js)
	if m == nil {
		return nil, fmt.Errorf("videasy instrumentation: string table: %w", provider.ErrUpstreamChanged)
	}
	// The table is a JS array literal of quoted strings. Parse it as JSON-like by
	// wrapping in brackets and using a tolerant decoder: entries are double-quoted
	// JS strings with escapes; some may be single-quoted in theory, but observed
	// blobs use double quotes. Fall back to a manual scanner.
	raw := "[" + m[1] + "]"
	var table []string
	if err := json.Unmarshal([]byte(raw), &table); err == nil {
		return table, nil
	}
	// Manual scan for JS string literals.
	table, err := scanJSStrings(m[1])
	if err != nil {
		return nil, fmt.Errorf("videasy instrumentation: string table parse: %w", err)
	}
	if len(table) == 0 {
		return nil, fmt.Errorf("videasy instrumentation: empty string table: %w", provider.ErrUpstreamChanged)
	}
	return table, nil
}

// scanJSStrings parses a comma-separated list of JS quoted strings.
func scanJSStrings(s string) ([]string, error) {
	var out []string
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ',' || s[i] == ' ' || s[i] == '\n' || s[i] == '\r' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		q := s[i]
		if q != '"' && q != '\'' {
			// skip unknown token
			i++
			continue
		}
		i++
		var b strings.Builder
		for i < len(s) {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				b.WriteByte(c)
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
			if c == q {
				i++
				break
			}
			b.WriteByte(c)
			i++
		}
		// Unescape via JSON string rules by forcing double quotes.
		val := b.String()
		if q == '\'' {
			val = strings.ReplaceAll(val, `\"`, `"`)
			val = strings.ReplaceAll(val, `'`, `\'`)
		}
		var unquoted string
		if err := json.Unmarshal([]byte(`"`+val+`"`), &unquoted); err != nil {
			// best effort: keep raw
			unquoted = val
		}
		out = append(out, unquoted)
	}
	return out, nil
}

func lastIntArg(expr string) (int64, error) {
	m := regexp.MustCompile(`,(-?\d+)\s*$`).FindStringSubmatch(expr)
	if m == nil {
		return 0, fmt.Errorf("missing trailing int")
	}
	return strconv.ParseInt(m[1], 10, 64)
}
func parseInstrI(js string, table []string) (string, error) {
	m := reInstrI.FindStringSubmatch(js)
	if m == nil {
		return "", fmt.Errorf("videasy instrumentation: i field: %w", provider.ErrUpstreamChanged)
	}
	idx, err := strconv.Atoi(m[2])
	if err != nil || idx < 0 || idx >= len(table) {
		return "", fmt.Errorf("videasy instrumentation: i index: %w", provider.ErrUpstreamChanged)
	}
	return table[idx], nil
}

// computeState reproduces the program's checksum+state computation.
func computeState(js string, table []string, nObj map[string]int32, dStr string) (map[string]int, error) {
	im := strings.Index(js, ",state:")
	if im < 0 {
		return nil, fmt.Errorf("videasy instrumentation: state marker: %w", provider.ErrUpstreamChanged)
	}
	lo := im - 1200
	if lo < 0 {
		lo = 0
	}
	seg := js[lo:im]

	fieldMatches := reStateField.FindAllStringSubmatch(seg, -1)
	if len(fieldMatches) != 4 {
		return nil, fmt.Errorf("videasy instrumentation: state fields=%d: %w", len(fieldMatches), provider.ErrUpstreamChanged)
	}

	seedMatch := reSeed.FindStringSubmatch(js)
	if seedMatch == nil {
		return nil, fmt.Errorf("videasy instrumentation: seeds: %w", provider.ErrUpstreamChanged)
	}
	seedA, _ := strconv.ParseInt(seedMatch[1], 10, 64)
	seedB, err := lastIntArg(seedMatch[2])
	if err != nil {
		return nil, fmt.Errorf("videasy instrumentation: seedB: %w", err)
	}
	seedC, _ := strconv.ParseInt(seedMatch[3], 10, 64)
	seedD, err := lastIntArg(seedMatch[4])
	if err != nil {
		return nil, fmt.Errorf("videasy instrumentation: seedD: %w", err)
	}

	// navConcat order comes from the first checksum's n[...] references.
	ckMatches := reChecksum.FindAllStringSubmatch(seg, -1)
	if len(ckMatches) < 2 {
		// try a wider window
		ckMatches = reChecksum.FindAllStringSubmatch(js[max(0, im-2000):im], -1)
	}
	if len(ckMatches) < 2 {
		return nil, fmt.Errorf("videasy instrumentation: checksums: %w", provider.ErrUpstreamChanged)
	}
	// The nav field order is the sequence of n[T[idx]] references in the checksum expression.
	// Use the full checksum expression area to capture order.
	ckArea := seg
	navIdxs := reNavField.FindAllStringSubmatch(ckArea, -1)
	if len(navIdxs) < 4 {
		return nil, fmt.Errorf("videasy instrumentation: nav fields: %w", provider.ErrUpstreamChanged)
	}
	sep := ","
	if m := reSep.FindStringSubmatch(ckArea); m != nil {
		idx, _ := strconv.Atoi(m[1])
		if idx >= 0 && idx < len(table) {
			sep = table[idx]
		}
	}

	// Build navConcat using first 4 distinct n refs in order (the 4 nav keys).
	seen := map[string]bool{}
	var navKeys []string
	for _, m := range navIdxs {
		idx, _ := strconv.Atoi(m[1])
		if idx < 0 || idx >= len(table) {
			continue
		}
		k := table[idx]
		if seen[k] {
			continue
		}
		seen[k] = true
		navKeys = append(navKeys, k)
		if len(navKeys) == 4 {
			break
		}
	}
	if len(navKeys) != 4 {
		return nil, fmt.Errorf("videasy instrumentation: nav keys=%d: %w", len(navKeys), provider.ErrUpstreamChanged)
	}
	parts := make([]string, 4)
	for i, k := range navKeys {
		v, ok := nObj[k]
		if !ok {
			return nil, fmt.Errorf("videasy instrumentation: missing nav key %q: %w", k, provider.ErrUpstreamChanged)
		}
		parts[i] = strconv.FormatInt(int64(v), 10)
	}
	navConcat := strings.Join(parts, sep)

	ck1 := capChecksum(dStr, uint32(seedA)^capChecksum(navConcat, uint32(seedB)))
	ck2 := capChecksum(dStr, uint32(seedC)^capChecksum(navConcat, uint32(seedD)))
	_ = ck1
	_ = ck2
	// Map checksum var names to values by order of appearance.
	ckVals := []uint32{ck1, ck2}
	ckByVar := map[string]uint32{}
	for i, m := range ckMatches {
		if i < len(ckVals) {
			ckByVar[m[1]] = ckVals[i]
		}
	}

	state := map[string]int{}
	for _, f := range fieldMatches {
		keyIdx, _ := strconv.Atoi(f[1])
		if keyIdx < 0 || keyIdx >= len(table) {
			return nil, fmt.Errorf("videasy instrumentation: state key index: %w", provider.ErrUpstreamChanged)
		}
		key := table[keyIdx]
		nv, ok := nObj[key]
		if !ok {
			return nil, fmt.Errorf("videasy instrumentation: missing state key %q: %w", key, provider.ErrUpstreamChanged)
		}
		xor, _ := strconv.ParseInt(f[2], 10, 64)
		extra := uint32(0)
		if f[3] != "" {
			if v, ok := ckByVar[f[3]]; ok {
				extra = v
			} else {
				return nil, fmt.Errorf("videasy instrumentation: unknown checksum var %q: %w", f[3], provider.ErrUpstreamChanged)
			}
		}
		mixed := (uint32(nv) ^ uint32(xor) ^ extra) & 2147483647
		state[key] = int(mixed%900000) + 100000
	}
	return state, nil
}

// capChecksum is the U() hash used by the instrumentation program.
func capChecksum(s string, seed uint32) uint32 {
	sum := seed
	for i := 0; i < len(s); i++ {
		sum ^= uint32(s[i])
		sum = sum + (sum << 1) + (sum << 4) + (sum << 7) + (sum << 8) + (sum << 24)
	}
	return sum
}

// canonicalJSON is the q() serializer used by the instrumentation program:
// sorted object keys, undefined-omitted object values, undefined array holes
// become null, and non-finite numbers become null.
func canonicalJSON(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if x != x || x > 1e308 || x < -1e308 {
			return "null"
		}
		// match JS String(number) for integers
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		b, _ := json.Marshal(x)
		return string(b)
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			s := canonicalJSON(item)
			if s == "" {
				s = "null"
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		first := true
		for _, k := range keys {
			s := canonicalJSON(x[k])
			if s == "" {
				continue
			}
			if !first {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			b.WriteString(s)
			first = false
		}
		b.WriteByte('}')
		return b.String()
	default:
		b, _ := json.Marshal(x)
		if string(b) == "null" {
			return "null"
		}
		return string(b)
	}
}

// buildReport returns the fabricated browser report the instrumentation
// program signs. Values are static and intentionally generic (headless-like),
// matching the shape the challenge validator accepts.
func buildReport() map[string]any {
	nav := map[string]any{
		"ua":        config.DesktopUserAgent,
		"platform":  "MacIntel",
		"languages": "en-US",
		"hc":        8,
		"tz":        "Asia/Calcutta",
		"brands":    "HeadlessChrome/134,Not/A)Brand/8,Chromium/134",
		"brave":     false,
		"ddg":       false,
		"gl":        "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (LLVM 10.0.0) (0x0000C0DE)), SwiftShader driver)",
		"webdriver": true,
	}
	return map[string]any{
		"ag": []any{"cdp_trap"},
		"bh": nil,
		"ce": 0,
		"el": 613,
		"hp": map[string]any{
			"cdp": true,
			"doc": false,
			"ha":  []any{"lang"},
			"nav": nav,
		},
		"ia": nil,
		"p": map[string]any{
			"activeText":       []any{"rgb(255, 0, 0)", false},
			"cv":               []any{1, 2670},
			"deviceMemory":     8,
			"em":               []any{128, 84},
			"engine":           map[string]any{"hasChrome": false, "hasMozInnerScreenX": false},
			"evalLen":          33,
			"fm":               1157,
			"fontWidths":       []any{1201, 1157, 1080, 1201, 1157, 1157, 1157, 1157, 1198, 1157, 1157, 1157, 1204, 1157, 1157, 1157, 1157},
			"glsh":             map[string]any{"r": nav["gl"], "t": "glsl"},
			"gpu":              map[string]any{"a": "", "f": false, "n": true, "v": ""},
			"hev":              map[string]any{"ar": "x86", "bi": "64", "fl": "HeadlessChrome,Not/A)Brand,Chromium", "fv": "134.0.0.0", "pv": "10_15_7"},
			"ig":               []any{},
			"isExtended":       false,
			"juggler":          nil,
			"langs":            []any{1, true},
			"lies":             []any{},
			"mainNav":          nav,
			"maxTouchPoints":   0,
			"na":               127,
			"no":               []any{},
			"oscpu":            "__undefined",
			"outerWH":          []any{1280, 720},
			"pdfViewerEnabled": false,
			"plugins":          map[string]any{"length": 0},
			"productSub":       "20030107",
			"screen":           map[string]any{"dpr": 1, "height": 720, "width": 1280},
			"sd":               []any{},
			"stealth":          map[string]any{"iframe": false, "runtime": false},
			"tamper": map[string]any{
				"fnToString":        true,
				"getImageData":      true,
				"getParameterWebGL": true,
				"permissionsQuery":  true,
				"toDataURL":         true,
			},
			"ua":            config.DesktopUserAgent,
			"uaData":        map[string]any{"brands": []any{"HeadlessChrome/134", "Not/A)Brand/8", "Chromium/134"}, "mobile": false},
			"uaDataPresent": true,
			"voices":        []any{180, 0},
			"webdriver":     true,
			"workerNav": map[string]any{
				"ua":        config.DesktopUserAgent,
				"platform":  "MacIntel",
				"languages": "en-US",
				"hc":        8,
				"tz":        "Asia/Calcutta",
				"brands":    "",
				"brave":     false,
				"ddg":       false,
				"gl":        nav["gl"],
				"webdriver": true,
			},
		},
		"v":  1,
		"vp": []any{1280, 720},
	}
}

// evalDOMSegment executes the randomized DOM-mixing segment from the
// instrumentation blob and returns the resulting name->int32 map (nObj).
// The segment is deterministic JS; we evaluate it with node which is used only
// for this small, sandboxed computation (no browser, no Python).
func evalDOMSegment(js string, table []string) (map[string]int32, error) {
	segStart := reSegStart.FindStringIndex(js)
	if segStart == nil {
		return nil, fmt.Errorf("videasy instrumentation: dom segment: %w", provider.ErrUpstreamChanged)
	}
	tail := js[segStart[0]:]
	endIdx := strings.Index(tail, "})(),")
	if endIdx < 0 {
		endIdx = strings.Index(tail, "})();")
	}
	if endIdx < 0 {
		return nil, fmt.Errorf("videasy instrumentation: dom segment end: %w", provider.ErrUpstreamChanged)
	}
	segBody := tail[:endIdx+4]
	// fab-test shape: take inner body (strip trailing })()) and wrap.
	if len(segBody) < 4 {
		return nil, fmt.Errorf("videasy instrumentation: dom segment short: %w", provider.ErrUpstreamChanged)
	}
	segBody = segBody[:len(segBody)-4]

	tname := ""
	if m := regexp.MustCompile(`var (_T\w+)=`).FindStringSubmatch(js); m != nil {
		tname = m[1]
	}
	if tname == "" {
		return nil, fmt.Errorf("videasy instrumentation: table name: %w", provider.ErrUpstreamChanged)
	}

	tableJSON, err := json.Marshal(table)
	if err != nil {
		return nil, err
	}
	script := fmt.Sprintf(`const %s=%s;const navigator={userAgent:%q};function makeEl(){const el={children:[],textContent:"",parentNode:null,style:{},appendChild(c){c.parentNode=el;el.children.push(c);return c;},removeChild(c){const i=el.children.indexOf(c);if(i>=0)el.children.splice(i,1);c.parentNode=null;return c;}};Object.defineProperty(el,"lastElementChild",{get(){return el.children[el.children.length-1]||null;}});return el;}const document={body:makeEl(),createElement:()=>makeEl()};const r=(function(){%s})();process.stdout.write(JSON.stringify(r));`, tname, string(tableJSON), config.DesktopUserAgent, segBody)

	out, err := runNode(script)
	if err != nil {
		return nil, fmt.Errorf("videasy instrumentation: dom eval: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("videasy instrumentation: dom eval decode: %w (%s)", err, string(out))
	}
	nObj := make(map[string]int32, len(raw))
	for k, v := range raw {
		switch n := v.(type) {
		case float64:
			nObj[k] = int32(int64(n))
		default:
			return nil, fmt.Errorf("videasy instrumentation: dom value type %T: %w", v, provider.ErrUpstreamChanged)
		}
	}
	if len(nObj) != 4 {
		return nil, fmt.Errorf("videasy instrumentation: dom result size %d: %w", len(nObj), provider.ErrUpstreamChanged)
	}
	return nObj, nil
}

// runNode executes a small JS snippet with node and returns stdout.
func runNode(script string) ([]byte, error) {
	// Node evaluates only the challenge's deterministic DOM-mixing segment.
	for _, name := range []string{"node", "bun"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		cmd := exec.Command(path, "-e", script)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s: %w (%s)", name, err, strings.TrimSpace(stderr.String()))
		}
		out := bytes.TrimSpace(stdout.Bytes())
		if len(out) == 0 {
			return nil, fmt.Errorf("%s: empty output (%s)", name, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	return nil, fmt.Errorf("videasy instrumentation: no js runtime: %w", provider.ErrUpstreamChanged)
}
