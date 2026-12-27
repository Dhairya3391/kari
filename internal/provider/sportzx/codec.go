package sportzx

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Scheme constants recovered from the SportzX 3.2 APK (com.sportzx.live).
// The key material derives only from the APK signing certificate digest, so
// payloads decode offline without the app.
const (
	// certSHA256Hex is the SHA-256 of the APK signing certificate DER.
	certSHA256Hex = "1676ec7db4771b0d826d70369b579684b182d2c0133be041bdd55f5d6d79a98b"
	// packageName is the Android package name mixed into the V4 KDF.
	packageName = "com.sportzx.live"
	// v3Domain is the 8-byte PRF domain for V3 payloads.
	v3Domain = "SXR3/kdf"
	// v4SaltHex is the 32-byte constant the native V4 decoder decrypted into
	// memory at load.
	v4SaltHex = "4adba5957f758ed2c0bd05285ec384687305bdf1468ca9766eec4829354b1d07"
)

// pepper is the V3 sponge PRF pepper recovered from the app.
var pepper = []byte{
	0xB1, 0x65, 0x7D, 0xE3, 0x09, 0xD6, 0xE7, 0x90,
	0x60, 0x7A, 0x5C, 0x4E, 0xE7, 0xD1, 0xAF, 0x48,
	0x53, 0xF5, 0x71, 0x85, 0x7D, 0xC9, 0x65, 0xE6,
	0x5C, 0xB5, 0x67, 0x43, 0x92, 0x3A, 0x45, 0x79,
}

// blockConstants are the four domain words seeded into every V3 block.
var blockConstants = [4]uint32{0x53585233, 0x9E3779B9, 0x7D3CA820, 0xC2B2AE3D}

// legacyPairs are the hardcoded AES-CBC key/IV pairs used by the oldest
// payloads.
var legacyPairs = [][2]string{
	{"6ayJ7jo@ao#pxVc%", "HsjJTCA7jJztpL2w"},
	{"HmIcX6iHMHfI0zji", "MZ63rk5cIGYEy0GY"},
}

// decodePayload validates the base64url token and decodes it by the first
// payload byte: 0x04 is V4, 0x03 is V3, anything else is legacy AES-CBC.
func decodePayload(token string) ([]byte, error) {
	raw, err := decodeBase64Token(token)
	if err != nil {
		return nil, fmt.Errorf("sportzx decode token: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("sportzx decode token: empty payload")
	}
	switch raw[0] {
	case 4:
		return decodeV4(raw)
	case 3:
		return decodeV3(raw)
	default:
		return decodeLegacy(token)
	}
}

// decodeBase64Token accepts URL-safe or standard base64 with or without
// padding, mirroring the app's tolerant decoder.
func decodeBase64Token(token string) ([]byte, error) {
	s := strings.TrimSpace(token)
	if s == "" {
		return nil, errors.New("empty token")
	}
	replaced := strings.NewReplacer("-", "+", "_", "/").Replace(s)
	replaced = strings.TrimRight(replaced, "=")
	raw, err := base64.RawStdEncoding.DecodeString(replaced)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// decodeV4 decodes the V4 layout:
//
//	0x04 || kdf_nonce[16] || gcm_nonce[12] || ciphertext ||
//	gcm_tag[16] || hmac_tag[32]
//
// with prk = HMAC-SHA256(kdf_nonce, cert || package || salt), the AES-128-GCM
// key and HMAC key derived from prk, and the 29-byte header as GCM AAD.
func decodeV4(raw []byte) ([]byte, error) {
	if len(raw) < 29+48 {
		return nil, errors.New("sportzx V4: payload too short")
	}
	kdfNonce := raw[1:17]
	gcmNonce := raw[17:29]
	ciphertext := raw[29 : len(raw)-48]
	gcmTag := raw[len(raw)-48 : len(raw)-32]
	hmacTag := raw[len(raw)-32:]

	encKey, macKey := v4Derive(kdfNonce)
	expected := hmacSHA256(macKey, raw[:len(raw)-32])
	if !hmac.Equal(expected, hmacTag) {
		return nil, errors.New("sportzx V4: HMAC tag mismatch")
	}

	block, err := aes.NewCipher(encKey[:16])
	if err != nil {
		return nil, fmt.Errorf("sportzx V4: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sportzx V4: gcm: %w", err)
	}
	sealed := make([]byte, 0, len(ciphertext)+len(gcmTag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, gcmTag...)
	plain, err := gcm.Open(nil, gcmNonce, sealed, raw[:29])
	if err != nil {
		return nil, fmt.Errorf("sportzx V4: decrypt: %w", err)
	}
	return plain, nil
}

// v4Derive returns the AES key and HMAC key for one V4 kdf nonce.
func v4Derive(kdfNonce []byte) (encKey, macKey []byte) {
	salt := mustHex(v4SaltHex)
	cert := mustHex(certSHA256Hex)
	material := make([]byte, 0, len(cert)+len(packageName)+len(salt))
	material = append(material, cert...)
	material = append(material, packageName...)
	material = append(material, salt...)
	prk := hmacSHA256(kdfNonce, material)
	encKey = hmacSHA256(prk, []byte("sx2/v4/enc\x01"))
	macKey = hmacSHA256(prk, []byte("sx2/v4/mac\x01"))
	return encKey, macKey
}

// decodeV3 decodes the V3 layout:
//
//	0x03 || nonce[16] || words[12] || ciphertext || tag[16]
//
// with the key and MAC derived from a custom sponge PRF over the certificate
// digest, pepper, nonce, and the fixed PRF domain.
func decodeV3(raw []byte) ([]byte, error) {
	if len(raw) < 45 {
		return nil, errors.New("sportzx V3: payload too short")
	}
	nonce := raw[1:17]
	var nonceWords [3]uint32
	for i := 0; i < 3; i++ {
		nonceWords[i] = binary.LittleEndian.Uint32(raw[17+i*4 : 21+i*4])
	}
	ciphertext := raw[29 : len(raw)-16]
	tag := raw[len(raw)-16:]

	key, macKey := sxrDerive(mustHex(certSHA256Hex), nonce, []byte(v3Domain))
	if !verifyV3Tag(macKey, raw, ciphertext, tag) {
		return nil, errors.New("sportzx V3: tag mismatch")
	}

	plain := make([]byte, len(ciphertext))
	var offset int
	for counter := 0; offset < len(ciphertext); counter++ {
		stream := sxrBlock(key, nonceWords, uint32(counter))
		for i := 0; i < len(stream) && offset < len(ciphertext); i++ {
			plain[offset] = ciphertext[offset] ^ stream[i]
			offset++
		}
	}
	return plain, nil
}

// verifyV3Tag recomputes the V3 authentication tag over the MAC key and
// payload prefix using the sponge PRF.
func verifyV3Tag(macKey, raw, ciphertext, tag []byte) bool {
	state, buf, pos := spongeInit()
	pos = spongeAbsorb(&state, &buf, pos, macKey)
	pos = spongeAbsorb(&state, &buf, pos, raw[:29])
	pos = spongeAbsorb(&state, &buf, pos, ciphertext)
	pos = spongeAbsorb(&state, &buf, pos, macKey)
	digest := spongeFinal(&state, &buf, pos)
	return hmac.Equal(digest[:16], tag)
}

// rotl32 rotates x left by n bits.
func rotl32(x uint32, n uint) uint32 {
	return (x << n) | (x >> (32 - n))
}

// permute applies the ten ChaCha-like rounds to the sponge state in place.
func permute(s *[16]uint32) {
	qr := func(a, b, c, d int) {
		s[a] += s[b]
		s[d] = rotl32(s[d]^s[a], 13)
		s[c] += s[d]
		s[b] = rotl32(s[b]^s[c], 17)
		s[a] += s[b]
		s[d] = rotl32(s[d]^s[a], 9)
		s[c] += s[d]
		s[b] = rotl32(s[b]^s[c], 25)
	}
	for round := 0; round < 10; round++ {
		qr(0, 4, 8, 12)
		qr(1, 5, 9, 13)
		qr(2, 6, 10, 14)
		qr(3, 7, 11, 15)
		qr(0, 5, 10, 15)
		qr(1, 6, 11, 12)
		qr(2, 7, 8, 13)
		qr(3, 4, 9, 14)
	}
}

// spongeInit seeds the sponge state and returns the empty 32-byte rate buffer.
func spongeInit() ([16]uint32, [32]byte, int) {
	var state [16]uint32
	for i := range state {
		state[i] = 0x9E3779B9 * uint32(i+1)
	}
	return state, [32]byte{}, 0
}

// spongeAbsorb mixes data into the sponge, permuting every 32-byte rate block.
func spongeAbsorb(state *[16]uint32, buf *[32]byte, pos int, data []byte) int {
	for _, b := range data {
		buf[pos] = b
		pos++
		if pos == 32 {
			for j := 0; j < 8; j++ {
				state[j] ^= binary.LittleEndian.Uint32(buf[j*4 : j*4+4])
			}
			permute(state)
			pos = 0
		}
	}
	return pos
}

// spongeFinal pads the rate buffer, permutes once, and returns the first
// 32 bytes of state as little-endian words.
func spongeFinal(state *[16]uint32, buf *[32]byte, pos int) []byte {
	buf[pos] = 0x80
	for i := pos + 1; i < 32; i++ {
		buf[i] = 0
	}
	for j := 0; j < 8; j++ {
		state[j] ^= binary.LittleEndian.Uint32(buf[j*4 : j*4+4])
	}
	permute(state)
	out := make([]byte, 32)
	for i := 0; i < 8; i++ {
		binary.LittleEndian.PutUint32(out[i*4:i*4+4], state[i])
	}
	return out
}

// sponge runs the full sponge PRF over data.
func sponge(data []byte) []byte {
	state, buf, pos := spongeInit()
	pos = spongeAbsorb(&state, &buf, pos, data)
	return spongeFinal(&state, &buf, pos)
}

// sxrDerive derives the 8-word stream key and 32-byte MAC key from the
// certificate digest, nonce, and PRF domain.
func sxrDerive(cert, nonce, domain []byte) (key [8]uint32, macKey []byte) {
	material := make([]byte, 0, len(domain)+len(cert)+len(pepper)+len(nonce))
	material = append(material, domain...)
	material = append(material, cert...)
	material = append(material, pepper...)
	material = append(material, nonce...)
	prf := sponge(material)
	keyBytes := sponge(append(append([]byte(nil), prf...), 0x01))
	macKey = sponge(append(append([]byte(nil), prf...), 0x02))
	for i := 0; i < 8; i++ {
		key[i] = binary.LittleEndian.Uint32(keyBytes[i*4 : i*4+4])
	}
	return key, macKey
}

// sxrBlock produces one 64-byte V3 keystream block.
func sxrBlock(key [8]uint32, nonceWords [3]uint32, counter uint32) []byte {
	var base [16]uint32
	copy(base[:4], blockConstants[:])
	copy(base[4:12], key[:])
	base[12] = counter
	copy(base[13:16], nonceWords[:])
	x := base
	permute(&x)
	out := make([]byte, 64)
	for i := 0; i < 16; i++ {
		binary.LittleEndian.PutUint32(out[i*4:i*4+4], x[i]+base[i])
	}
	return out
}

// decodeLegacy decodes the oldest base64 + AES-CBC payloads.
func decodeLegacy(token string) ([]byte, error) {
	raw, err := decodeBase64Token(token)
	if err != nil {
		return nil, fmt.Errorf("sportzx legacy: %w", err)
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, errors.New("sportzx legacy: invalid ciphertext length")
	}
	for _, pair := range legacyPairs {
		block, err := aes.NewCipher([]byte(pair[0]))
		if err != nil {
			continue
		}
		plain := make([]byte, len(raw))
		cipher.NewCBCDecrypter(block, []byte(pair[1])).CryptBlocks(plain, raw)
		plain = trimPKCS7(plain)
		trimmed := strings.TrimLeft(strings.TrimPrefix(string(plain), "\ufeff"), " \t\r\n")
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return []byte(trimmed), nil
		}
	}
	return nil, errors.New("sportzx legacy: decode failed")
}

// trimPKCS7 removes valid PKCS#7 padding from plain, leaving plain unchanged
// when the final bytes are not valid padding.
func trimPKCS7(plain []byte) []byte {
	if len(plain) == 0 {
		return plain
	}
	pad := int(plain[len(plain)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(plain) {
		return plain
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return plain
		}
	}
	return plain[:len(plain)-pad]
}

// hmacSHA256 computes HMAC-SHA256(key, data).
func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// mustHex decodes a trusted hex constant.
func mustHex(s string) []byte {
	out, err := hex.DecodeString(s)
	if err != nil {
		return nil
	}
	return out
}
