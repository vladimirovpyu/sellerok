package crypto_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/sellerok/sellerok/internal/core/crypto"
)

// testKey — детерминированный мастер-ключ для тестов.
const testKey = "0123456789abcdef0123456789abcdef"

func TestEncryptDecryptRoundtrip(t *testing.T) {
	c, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []string{
		"",
		"a",
		"ozon-api-key-0123456789",
		strings.Repeat("x", 4096),
		"ключ с юникодом: секрет 🔐",
	}

	for _, plaintext := range cases {
		envelope, err := c.EncryptString(plaintext)
		if err != nil {
			t.Fatalf("EncryptString(%q): %v", plaintext, err)
		}

		got, err := c.DecryptString(envelope)
		if err != nil {
			t.Fatalf("DecryptString(%q): %v", plaintext, err)
		}
		if got != plaintext {
			t.Errorf("roundtrip mismatch: got %q, want %q", got, plaintext)
		}
	}
}

// TestNonceIsRandom проверяет, что одинаковый открытый текст даёт разный
// шифротекст: иначе утечка равенства секретов и повтор nonce в GCM.
func TestNonceIsRandom(t *testing.T) {
	c, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	first, err := c.EncryptString("same-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	second, err := c.EncryptString("same-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	if bytes.Equal(first, second) {
		t.Fatal("ciphertexts must differ: nonce is not random")
	}
	// Шифротекст не должен содержать открытый текст.
	if bytes.Contains(first, []byte("same-secret")) {
		t.Fatal("ciphertext must not contain plaintext")
	}
}

// TestTamperDetection проверяет аутентификацию GCM: изменение любого байта
// конверта (включая nonce и тег) обязано приводить к ошибке.
func TestTamperDetection(t *testing.T) {
	c, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	envelope, err := c.EncryptString("sensitive-key")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	for i := range envelope {
		tampered := make([]byte, len(envelope))
		copy(tampered, envelope)
		tampered[i] ^= 0xFF

		if _, err := c.Decrypt(tampered); err == nil {
			t.Fatalf("tampering at byte %d must be detected", i)
		}
	}
}

// TestWrongKeyFails проверяет, что чужим мастер-ключом расшифровать нельзя.
func TestWrongKeyFails(t *testing.T) {
	enc, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	envelope, err := enc.EncryptString("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	other, err := crypto.New([]byte("ffffffffffffffffffffffffffffffff"))
	if err != nil {
		t.Fatalf("New other: %v", err)
	}

	if _, err := other.Decrypt(envelope); !errors.Is(err, crypto.ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed, got %v", err)
	}
}

// TestEnvelopeVersion проверяет отказ на неизвестной версии формата
// и на слишком коротком входе.
func TestEnvelopeVersion(t *testing.T) {
	c, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	envelope, err := c.EncryptString("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	future := make([]byte, len(envelope))
	copy(future, envelope)
	future[0] = 99
	if _, err := c.Decrypt(future); !errors.Is(err, crypto.ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope for unknown version, got %v", err)
	}

	if _, err := c.Decrypt([]byte{1, 2, 3}); !errors.Is(err, crypto.ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope for short input, got %v", err)
	}
}

func TestKeySizeValidation(t *testing.T) {
	if _, err := crypto.New([]byte("too-short")); !errors.Is(err, crypto.ErrInvalidKeySize) {
		t.Fatalf("expected ErrInvalidKeySize, got %v", err)
	}
	if _, err := crypto.New(make([]byte, 33)); !errors.Is(err, crypto.ErrInvalidKeySize) {
		t.Fatalf("expected ErrInvalidKeySize for 33 bytes, got %v", err)
	}
}

// TestParseKeyHexAndRaw проверяет оба поддерживаемых формата ENCRYPTION_KEY.
func TestParseKeyHexAndRaw(t *testing.T) {
	// 64 hex-символа -> 32 байта.
	hexKey := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	parsed, err := crypto.ParseKey(hexKey)
	if err != nil {
		t.Fatalf("ParseKey(hex): %v", err)
	}
	if len(parsed) != crypto.KeySize {
		t.Fatalf("hex key length = %d, want %d", len(parsed), crypto.KeySize)
	}
	if parsed[0] != 0x00 || parsed[31] != 0x1f {
		t.Fatalf("hex decoding produced wrong bytes: %v", parsed)
	}

	// Ровно 32 сырых байта.
	if parsed, err = crypto.ParseKey(testKey); err != nil {
		t.Fatalf("ParseKey(raw): %v", err)
	}
	if string(parsed) != testKey {
		t.Fatalf("raw key mismatch: %q", parsed)
	}

	// Некорректная длина.
	if _, err := crypto.ParseKey("short"); err == nil {
		t.Fatal("expected error for short key")
	}
}

func TestNewFromEnv(t *testing.T) {
	t.Setenv(crypto.EncryptionKeyEnv, "")
	if _, err := crypto.NewFromEnv(); err == nil {
		t.Fatal("empty ENCRYPTION_KEY must be an error")
	}

	t.Setenv(crypto.EncryptionKeyEnv, testKey)
	c, err := crypto.NewFromEnv()
	if err != nil {
		t.Fatalf("NewFromEnv: %v", err)
	}
	envelope, err := c.EncryptString("x")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := c.Decrypt(envelope); err != nil {
		t.Fatalf("decrypt: %v", err)
	}
}

// TestFingerprintStability проверяет, что отпечаток детерминирован для одного
// ключа, различается для разных секретов и не раскрывает сам секрет.
func TestFingerprintStability(t *testing.T) {
	c, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	same, err := crypto.New([]byte(testKey))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	secret := "ozon-api-key-abcdef"
	fp := c.Fingerprint(secret)

	if fp != same.Fingerprint(secret) {
		t.Fatal("fingerprint must be stable for the same key and secret")
	}
	if fp == c.Fingerprint("another-secret") {
		t.Fatal("different secrets must have different fingerprints")
	}
	if strings.Contains(fp, secret) {
		t.Fatal("fingerprint must not contain the secret")
	}
	if len(fp) != 64 {
		t.Fatalf("fingerprint length = %d, want 64 hex chars", len(fp))
	}

	// Другой мастер-ключ даёт другой отпечаток того же секрета.
	other, err := crypto.New([]byte("ffffffffffffffffffffffffffffffff"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if other.Fingerprint(secret) == fp {
		t.Fatal("fingerprint must depend on the master key")
	}
}

func TestGenerateKey(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if len(key) != crypto.KeySize*2 {
		t.Fatalf("generated key length = %d, want %d", len(key), crypto.KeySize*2)
	}
	if _, err := crypto.ParseKey(key); err != nil {
		t.Fatalf("generated key must parse: %v", err)
	}

	// Сгенерированный ключ обязан быть принят конструктором.
	parsed, err := crypto.ParseKey(key)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	if _, err := crypto.New(parsed); err != nil {
		t.Fatalf("New with generated key: %v", err)
	}
}
