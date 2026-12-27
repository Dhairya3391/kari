package sportzx

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"
)

// encodeV4 builds a valid V4 token the way the SportzX native decoder emits
// it, so the test exercises the real codec path without a live upstream.
func encodeV4(t *testing.T, plain []byte) string {
	t.Helper()
	kdfNonce := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	gcmNonce := []byte{10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21}
	encKey, macKey := v4Derive(kdfNonce)
	header := make([]byte, 0, 29)
	header = append(header, 4)
	header = append(header, kdfNonce...)
	header = append(header, gcmNonce...)

	block, err := aes.NewCipher(encKey[:16])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	raw := append([]byte(nil), header...)
	raw = append(raw, gcm.Seal(nil, gcmNonce, plain, header)...)
	raw = append(raw, hmacSHA256(macKey, raw)...)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// encodeV3 builds a valid V3 token with the same sponge PRF the decoder
// verifies.
func encodeV3(t *testing.T, plain []byte) string {
	t.Helper()
	nonce := []byte{15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0}
	nonceWords := [3]uint32{0x11223344, 0x55667788, 0x99AABBCC}
	key, macKey := sxrDerive(mustHex(certSHA256Hex), nonce, []byte(v3Domain))

	prefix := make([]byte, 0, 29)
	prefix = append(prefix, 3)
	prefix = append(prefix, nonce...)
	for _, word := range nonceWords {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], word)
		prefix = append(prefix, buf[:]...)
	}
	ciphertext := make([]byte, len(plain))
	var offset int
	for counter := 0; offset < len(plain); counter++ {
		stream := sxrBlock(key, nonceWords, uint32(counter))
		for i := 0; i < len(stream) && offset < len(plain); i++ {
			ciphertext[offset] = plain[offset] ^ stream[i]
			offset++
		}
	}
	raw := append(append([]byte(nil), prefix...), ciphertext...)
	state, buf, pos := spongeInit()
	pos = spongeAbsorb(&state, &buf, pos, macKey)
	pos = spongeAbsorb(&state, &buf, pos, prefix)
	pos = spongeAbsorb(&state, &buf, pos, ciphertext)
	pos = spongeAbsorb(&state, &buf, pos, macKey)
	digest := spongeFinal(&state, &buf, pos)
	raw = append(raw, digest[:16]...)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// encodeLegacy builds a PKCS#7-padded AES-CBC payload with the first legacy
// key pair.
func encodeLegacy(t *testing.T, plain []byte) string {
	t.Helper()
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher([]byte(legacyPairs[0][0]))
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(legacyPairs[0][1])).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestDecodePayloadRoundTrip(t *testing.T) {
	plain := []byte(`[{"id":50004,"title":"UFC","cat":"UFC"}]`)
	tests := []struct {
		name  string
		token string
	}{
		{name: "v4", token: encodeV4(t, plain)},
		{name: "v3", token: encodeV3(t, plain)},
		{name: "legacy", token: encodeLegacy(t, plain)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodePayload(tt.token)
			if err != nil {
				t.Fatalf("decodePayload: %v", err)
			}
			if string(got) != string(plain) {
				t.Fatalf("plain = %q, want %q", got, plain)
			}
		})
	}
}

func TestDecodePayloadRejectsTampering(t *testing.T) {
	plain := []byte(`{"ok":true}`)
	for _, name := range []string{"v4", "v3"} {
		t.Run(name, func(t *testing.T) {
			var token string
			if name == "v4" {
				token = encodeV4(t, plain)
			} else {
				token = encodeV3(t, plain)
			}
			raw, err := decodeBase64Token(token)
			if err != nil {
				t.Fatalf("decode token: %v", err)
			}
			raw[len(raw)-1] ^= 0xFF
			if _, err := decodePayload(base64.RawURLEncoding.EncodeToString(raw)); err == nil {
				t.Fatal("expected tampered payload to fail")
			}
		})
	}
}

func TestDecodePayloadRejectsGarbage(t *testing.T) {
	for _, token := range []string{"", "!!!!", "AAAA"} {
		if _, err := decodePayload(token); err == nil {
			t.Errorf("decodePayload(%q) succeeded, want error", token)
		}
	}
}

func TestScalarStringAcceptsStringAndNumber(t *testing.T) {
	var payload struct {
		Num scalarString `json:"num"`
		Str scalarString `json:"str"`
	}
	if err := jsonUnmarshalForTest(`{"num":50004,"str":"1"}`, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Num != "50004" || payload.Str != "1" {
		t.Fatalf("scalar = (%q,%q), want (50004,1)", payload.Num, payload.Str)
	}
}

func TestLaneSourceSkipsDRMAndEmbeds(t *testing.T) {
	cases := []struct {
		name string
		lane channelLane
		ok   bool
	}{
		{
			name: "hls",
			lane: channelLane{Title: "FHD", Link: "https://cdn.example/live/master.m3u8"},
			ok:   true,
		},
		{
			name: "drm dash",
			lane: channelLane{Title: "FHD", Link: "https://cdn.example/live/dash/enc/abc/out/v1/x/cenc.mpd", API: "a:b", Type: "1"},
			ok:   false,
		},
		{
			name: "embed page",
			lane: channelLane{Title: "Embed", Link: "https://embed.example/watch?id=1", Type: "2"},
			ok:   false,
		},
		{
			name: "private host",
			lane: channelLane{Title: "Local", Link: "http://localhost/live/master.m3u8"},
			ok:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, ok := laneSource(tc.lane)
			if ok != tc.ok {
				t.Fatalf("laneSource ok = %v, want %v", ok, tc.ok)
			}
			if ok && !strings.HasPrefix(source.URL, "https://") {
				t.Fatalf("source URL = %q", source.URL)
			}
		})
	}
}
