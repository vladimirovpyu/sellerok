// Package crypto реализует симметричное шифрование секретов маркетплейсов
// (API-ключей и client_secret) алгоритмом AES-256-GCM.
//
// Согласно SPEC.md (раздел 4) ключи в таблице marketplace_connections хранятся
// только в зашифрованном виде. Мастер-ключ поступает из ENV (ENCRYPTION_KEY)
// и никогда не сохраняется в БД: компрометация дампа базы без мастер-ключа
// не раскрывает доступы к кабинетам продавцов.
//
// Формат шифротекста (конверт):
//
//	version(1) || nonce(12) || ciphertext+tag(N)
//
// Первый байт версии позволяет менять схему шифрования в будущем, не ломая
// уже сохранённые значения. GCM обеспечивает не только конфиденциальность,
// но и аутентификацию: подделка шифротекста обнаруживается при расшифровке.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// KeySize — размер мастер-ключа AES-256 в байтах.
const KeySize = 32

// NonceSize — размер nonce для GCM (рекомендованный стандартом).
const NonceSize = 12

// envelopeVersion — текущая версия формата конверта.
const envelopeVersion byte = 1

// EncryptionKeyEnv — имя переменной окружения с мастер-ключом.
const EncryptionKeyEnv = "ENCRYPTION_KEY"

// Ошибки пакета. Вынесены в переменные, чтобы вызывающий код мог
// проверять их через errors.Is и принимать решения (например, помечать
// подключение как требующее повторного ввода ключа).
var (
	// ErrInvalidKeySize возвращается, если мастер-ключ не равен 32 байтам.
	ErrInvalidKeySize = errors.New("crypto: encryption key must be exactly 32 bytes (AES-256)")
	// ErrInvalidEnvelope возвращается при повреждённом или неизвестном формате.
	ErrInvalidEnvelope = errors.New("crypto: invalid ciphertext envelope")
	// ErrDecryptFailed возвращается, если проверка целостности GCM не прошла.
	ErrDecryptFailed = errors.New("crypto: decryption failed: ciphertext is corrupted or key is wrong")
)

// Cipher шифрует и расшифровывает секреты одним мастер-ключом.
// Безопасен для конкурентного использования: AEAD из стандартной библиотеки
// не имеет изменяемого состояния.
type Cipher struct {
	aead cipher.AEAD
	// fingerprintKey — отдельный подключ, выведенный из мастер-ключа через
	// HKDF-подобное разделение. Нужен, чтобы один и тот же ключевой материал
	// не применялся напрямую и для шифрования, и для аутентификации.
	fingerprintKey []byte
}

// New создаёт Cipher из сырого мастер-ключа длиной ровно 32 байта.
func New(masterKey []byte) (*Cipher, error) {
	if len(masterKey) != KeySize {
		return nil, fmt.Errorf("%w: got %d bytes", ErrInvalidKeySize, len(masterKey))
	}

	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, fmt.Errorf("crypto: create AES cipher: %w", err)
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: create GCM: %w", err)
	}

	return &Cipher{
		aead:           aead,
		fingerprintKey: deriveSubkey(masterKey),
	}, nil
}

// deriveSubkey выводит независимый подключ из мастер-ключа.
// HMAC-SHA256 с фиксированной меткой даёт доменное разделение: подключ
// вычислительно не связан с ключом шифрования.
func deriveSubkey(masterKey []byte) []byte {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("sellerok:key-fingerprint:v1"))

	return mac.Sum(nil)
}

// NewFromEnv создаёт Cipher из переменной окружения ENCRYPTION_KEY.
//
// Значение может быть в двух форматах:
//   - hex-строка из 64 символов (64 hex = 32 байта) — рекомендуемый формат;
//   - произвольная строка ровно из 32 байт (например, сгенерированная паролем).
//
// Пустое значение — ошибка: приложение не должно стартовать без мастер-ключа,
// иначе подключения сохранятся в открытом виде или станут нечитаемыми.
func NewFromEnv() (*Cipher, error) {
	raw := strings.TrimSpace(os.Getenv(EncryptionKeyEnv))
	if raw == "" {
		return nil, fmt.Errorf("crypto: %s is required but not set", EncryptionKeyEnv)
	}

	key, err := ParseKey(raw)
	if err != nil {
		return nil, err
	}

	return New(key)
}

// ParseKey приводит строковое значение ENCRYPTION_KEY к 32 байтам.
// Сначала пробуется hex-декодирование, затем — трактовка как сырой строки.
func ParseKey(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)

	// 64 hex-символа — канонический способ задать 256-битный ключ.
	if len(trimmed) == KeySize*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil {
			return decoded, nil
		}
	}

	// Сырая строка должна быть ровно 32 байта.
	if len(trimmed) == KeySize {
		return []byte(trimmed), nil
	}

	return nil, fmt.Errorf(
		"crypto: %s must be 64 hex characters or exactly %d raw bytes, got %d characters",
		EncryptionKeyEnv, KeySize, len(trimmed),
	)
}

// GenerateKey возвращает новый случайный мастер-ключ в hex-виде.
// Используется для первичной настройки окружения.
func GenerateKey() (string, error) {
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return "", fmt.Errorf("crypto: generate key: %w", err)
	}

	return hex.EncodeToString(key), nil
}

// Encrypt шифрует открытый текст и возвращает конверт
// version || nonce || ciphertext+tag.
//
// Для каждого вызова генерируется новый случайный nonce: повторное
// использование nonce с одним ключом в GCM катастрофично для стойкости,
// поэтому он никогда не задаётся извне.
func (c *Cipher) Encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("crypto: generate nonce: %w", err)
	}

	// Seal добавляет тег аутентификации в конец.
	sealed := c.aead.Seal(nil, nonce, plaintext, nil)

	envelope := make([]byte, 0, 1+len(nonce)+len(sealed))
	envelope = append(envelope, envelopeVersion)
	envelope = append(envelope, nonce...)
	envelope = append(envelope, sealed...)

	return envelope, nil
}

// EncryptString — удобная обёртка над Encrypt для строковых секретов.
func (c *Cipher) EncryptString(plaintext string) ([]byte, error) {
	return c.Encrypt([]byte(plaintext))
}

// Decrypt расшифровывает конверт, созданный Encrypt.
func (c *Cipher) Decrypt(envelope []byte) ([]byte, error) {
	if len(envelope) < 1+NonceSize+c.aead.Overhead() {
		return nil, fmt.Errorf("%w: length %d is too short", ErrInvalidEnvelope, len(envelope))
	}

	if envelope[0] != envelopeVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidEnvelope, envelope[0])
	}

	nonce := envelope[1 : 1+NonceSize]
	ciphertext := envelope[1+NonceSize:]

	plaintext, err := c.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		// Не оборачиваем исходную ошибку: она не должна утекать наружу
		// и раскрывать детали криптографии.
		return nil, ErrDecryptFailed
	}

	return plaintext, nil
}

// DecryptString — удобная обёртка над Decrypt для строковых секретов.
func (c *Cipher) DecryptString(envelope []byte) (string, error) {
	plaintext, err := c.Decrypt(envelope)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}

// Fingerprint возвращает стабильный отпечаток секрета для отображения
// пользователю и поиска дублей (колонка key_fingerprint).
//
// Используется HMAC-SHA256 с мастер-ключом в роли ключа, а не голый SHA-256:
// злоумышленник с дампом БД не сможет перебором проверить догадки об API-ключе
// без знания мастер-ключа.
func (c *Cipher) Fingerprint(secret string) string {
	mac := hmac.New(sha256.New, c.fingerprintKey)
	mac.Write([]byte(secret))

	return hex.EncodeToString(mac.Sum(nil))
}
