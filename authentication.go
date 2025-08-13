package natsprovider

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcutil/base58"
	"github.com/nats-io/nats.go"
	"golang.org/x/crypto/scrypt"
)

const (
	nonceSize = 12
	saltSize  = 16
)

type ServiceConfig struct {
	ServiceName string    `json:"serviceName"`
	Nats        Nats      `json:"nats"`
	CreateAt    time.Time `json:"createAt"`
	UpdateAt    time.Time `json:"updateAt"`
}

func (u *ServiceConfig) Bytes() []byte {
	u.CreateAt = time.Now()
	u.UpdateAt = time.Now()

	data, err := json.Marshal(u)
	if err != nil {
		return nil
	}

	return data
}

type Nats struct {
	Name     string        `json:"name"`
	URL      string        `json:"url"`
	NKeySeed string        `json:"nkeyseed"`
	Timeout  time.Duration `json:"timeout"`
}

type Authentication struct {
	kv    nats.KeyValue
	key   string
	pass  []byte
	salt  []byte
	nonce []byte
}

func newAuthentication(user, pass string) (*Authentication, error) {
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	hash := sha256.Sum256([]byte(fmt.Sprintf("@%s#***@", user)))

	a := &Authentication{
		key:   fmt.Sprintf("%x", hash[5:20]),
		pass:  []byte(pass),
		salt:  salt,
		nonce: nonce,
	}

	return a, nil
}

func (a *Authentication) GetKey() string {
	return a.key
}

func (a *Authentication) Exists(client *Client) bool {
	var err error

	a.kv, err = client.js.KeyValue("bootstrap")
	if err != nil {
		return false
	}

	_, err = a.kv.Get(a.key)

	return !errors.Is(err, nats.ErrKeyNotFound)
}

func (a *Authentication) RotatePassword(pass string) error {
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("no se pudo generar salt: %w", err)
	}

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("no se pudo generar nonce: %w", err)
	}

	data, revision, err := a.Load()
	if err != nil {
		return fmt.Errorf("no se pudo cargar config para rotar: %w", err)
	}

	data.UpdateAt = time.Now()

	a.pass = []byte(pass)

	encoded, err := a.encryptAndEncode(data.Bytes(), salt, nonce)
	if err != nil {
		return fmt.Errorf("encryptAndEncode failed: %w", err)
	}

	_, err = a.kv.Update(a.key, encoded, revision)

	return err
}

func (a *Authentication) Update(cfg *ServiceConfig, revision uint64) error {
	if a.kv == nil {
		return errors.New("no se ha inicializado kv")
	}

	cfg.UpdateAt = time.Now()

	entry, err := a.kv.Get(a.key)
	if err != nil {
		return fmt.Errorf("no se pudo obtener clave actual para update: %w", err)
	}

	salt, nonce, _, err := a.parseEncryptedData(entry.Value())
	if err != nil {
		return fmt.Errorf("parse failed en update: %w", err)
	}

	encoded, err := a.encryptAndEncode(cfg.Bytes(), salt, nonce)
	if err != nil {
		return fmt.Errorf("encryptAndEncode failed: %w", err)
	}

	_, err = a.kv.Update(a.key, encoded, revision)

	return err
}

func (a *Authentication) Save(plaintext []byte) error {
	if a.kv == nil {
		return errors.New("no se ha inicializado kv")
	}

	var (
		salt     []byte
		nonce    []byte
		revision uint64
	)

	entry, err := a.kv.Get(a.key)
	if err != nil && !errors.Is(err, nats.ErrKeyNotFound) {
		return err
	}

	if entry != nil && entry.Value() != nil {
		salt, nonce, _, err = a.parseEncryptedData(entry.Value())
		if err != nil {
			return fmt.Errorf("parse failed: %w", err)
		}

		revision = entry.Revision()
	}

	if salt != nil {
		a.salt = salt
	}

	if nonce != nil {
		a.nonce = nonce
	}

	encoded, err := a.encryptAndEncode(plaintext, a.salt, a.nonce)
	if err != nil {
		return err
	}

	if revision != 0 {
		_, err = a.kv.Update(a.key, encoded, revision)
	} else {
		_, err = a.kv.Put(a.key, encoded)
	}

	return err
}

func (a *Authentication) Load() (*ServiceConfig, uint64, error) {
	if a.kv == nil {
		return nil, 0, errors.New("no se ha inicializado kv")
	}

	entry, err := a.kv.Get(a.key)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return nil, 0, fmt.Errorf("clave %s no encontrada en KV", a.key)
		}

		return nil, 0, fmt.Errorf("error al acceder a KV: %w", err)
	}

	if len(entry.Value()) < saltSize {
		return nil, 0, fmt.Errorf("dato en KV demasiado corto para salt")
	}

	data := base58.Decode(string(entry.Value()))

	salt, nonce, ciphertext, err := a.parseEncryptedData(data)
	if err != nil {
		return nil, 0, fmt.Errorf("parseEncryptedData failed: %w", err)
	}

	dKey, err := a.deriveKey(salt)
	if err != nil {
		return nil, 0, fmt.Errorf("key derivation failed: %w", err)
	}

	block, err := aes.NewCipher(dKey)
	if err != nil {
		return nil, 0, fmt.Errorf("NewCipher failed: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, 0, fmt.Errorf("NewGCM failed: %w", err)
	}

	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to decrypt: %w", err)
	}

	cfg := &ServiceConfig{}
	if err := json.Unmarshal(plaintext, cfg); err != nil {
		return nil, 0, fmt.Errorf("JSON demasiado corto para JSON: %w", err)
	}

	return cfg, entry.Revision(), nil
}

func (a *Authentication) UpdateForceNewSalt(cfg *ServiceConfig) error {
	if a.kv == nil {
		return errors.New("no se ha inicializado kv")
	}

	cfg.UpdateAt = time.Now()

	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("no se pudo generar salt: %w", err)
	}

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("no se pudo generar nonce: %w", err)
	}

	encoded, err := a.encryptAndEncode(cfg.Bytes(), salt, nonce)
	if err != nil {
		return fmt.Errorf("encryptAndEncode failed: %w", err)
	}

	_, err = a.kv.Put(a.key, encoded)

	return err
}

func (a *Authentication) RotateIfOlderThan(d time.Duration) (bool, error) {
	cfg, _, err := a.Load()
	if err != nil {
		return false, fmt.Errorf("no se pudo cargar config para rotar: %w", err)
	}

	if time.Since(cfg.UpdateAt) < d {
		return false, nil
	}

	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return false, fmt.Errorf("no se pudo generar nuevo salt: %w", err)
	}

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return false, fmt.Errorf("no se pudo generar nuevo nonce: %w", err)
	}

	cfg.UpdateAt = time.Now()

	encoded, err := a.encryptAndEncode(cfg.Bytes(), salt, nonce)
	if err != nil {
		return false, fmt.Errorf("encryptAndEncode failed: %w", err)
	}

	_, err = a.kv.Put(a.key, encoded)

	return true, err
}

func (a *Authentication) parseEncryptedData(data []byte) (salt, nonce, ciphertext []byte, err error) {
	if len(data) < saltSize+nonceSize {
		return nil, nil, nil, fmt.Errorf("data demasiado corta para salt y nonce")
	}

	salt = data[:saltSize]
	nonce = data[saltSize : saltSize+nonceSize]
	ciphertext = data[saltSize+nonceSize:]

	if len(ciphertext) == 0 {
		return nil, nil, nil, fmt.Errorf("ciphertext vacío")
	}

	return salt, nonce, ciphertext, nil
}

func (a *Authentication) deriveKey(salt []byte) ([]byte, error) {
	return scrypt.Key(a.pass, salt, 32768, 8, 1, 32)
}

func (a *Authentication) encryptAndEncode(plaintext, salt, nonce []byte) ([]byte, error) {
	dKey, err := a.deriveKey(salt)
	if err != nil {
		return nil, fmt.Errorf("derive key failed: %w", err)
	}

	block, err := aes.NewCipher(dKey)
	if err != nil {
		return nil, fmt.Errorf("NewCipher failed: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("NewGCM failed: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, plaintext, nil)

	result := append(salt, append(nonce, ciphertext...)...)

	return []byte(base58.Encode(result)), nil
}
