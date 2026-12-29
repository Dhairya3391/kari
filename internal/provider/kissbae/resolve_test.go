package kissbae

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func TestDecryptVidlyRoundTrip(t *testing.T) {
	t.Parallel()

	nonce := []byte("0123456789ab")
	plaintext := []byte(`{"sources":[{"url":"https://example.com/stream.m3u8"}]}`)

	// decryptVidly is a symmetric XOR stream cipher, so encrypting plaintext with
	// a given nonce produces the ciphertext that decryptVidly decodes back.
	seed := append(append([]byte(nil), nonce...), plaintext...)
	encrypted, err := decryptVidly("v1." + base64.RawURLEncoding.EncodeToString(seed))
	if err != nil {
		t.Fatalf("encrypt via decryptVidly: %v", err)
	}
	if bytes.Equal(encrypted, plaintext) {
		t.Fatalf("expected encrypted payload to differ from plaintext")
	}

	payload := append(append([]byte(nil), nonce...), encrypted...)
	got, err := decryptVidly("v1." + base64.RawURLEncoding.EncodeToString(payload))
	if err != nil {
		t.Fatalf("decryptVidly: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("got %q, want %q", got, plaintext)
	}
}
