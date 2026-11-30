package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/scrypt"
)

// Profile is one PBS server connection. Secrets (token secret, password,
// key passphrases) live in the OS keyring or the encrypted file store, never
// in the config file.
type Profile struct {
	Name          string `json:"name"`
	URL           string `json:"url"`
	Fingerprint   string `json:"fingerprint,omitempty"` // empty: system CAs, or ask on connect
	Insecure      bool   `json:"insecure,omitempty"`
	Auth          string `json:"auth"`           // "token", "password" or "oidc"
	User          string `json:"user,omitempty"` // token: user@realm!name; password: user@realm
	Realm         string `json:"realm,omitempty"`
	OIDCRedirect  string `json:"oidc_redirect,omitempty"`
	Datastore     string `json:"datastore,omitempty"` // set: start there, don't list datastores
	Namespace     string `json:"namespace,omitempty"` // set: start in this namespace of Datastore
	KeyFile       string `json:"key_file,omitempty"`
	MasterKeyFile string `json:"master_key_file,omitempty"`
}

const defaultOIDCRedirect = "http://127.0.0.1:8765/"

func (p Profile) redirect() string {
	if p.OIDCRedirect != "" {
		return p.OIDCRedirect
	}
	return defaultOIDCRedirect
}

type Config struct {
	Profiles []Profile `json:"profiles"`
}

func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "pbstui", "config.json")
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	return &c, json.Unmarshal(data, &c)
}

func (c *Config) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Secret kinds stored per profile.
const (
	secretLogin     = "secret"     // token secret or password
	secretKeyPass   = "keypass"    // encryption key file passphrase
	secretMasterKey = "masterpass" // master key passphrase
)

var secretKinds = []string{secretLogin, secretKeyPass, secretMasterKey}

const keyringService = "pbstui"

// keyringOK reports whether the OS keyring works; without it, secrets go to
// an encrypted file (vaultPath) unlocked with a password asked in the UI.
var keyringOK = sync.OnceValue(func() bool {
	_, err := keyring.Get(keyringService, "probe")
	return err == nil || errors.Is(err, keyring.ErrNotFound)
})

// errVaultLocked: the keyring is unavailable and the file store's password
// has not been entered yet.
var errVaultLocked = errors.New("secret store is locked")

var (
	vaultMu   sync.Mutex
	vaultPass string // empty: locked
	vaultPath = func() string {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		return filepath.Join(home, ".pbstui.db")
	}()
)

// vaultExists reports whether the file store has been created.
func vaultExists() bool { _, err := os.Stat(vaultPath); return err == nil }

func vaultKey(pass string, salt []byte) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(pass), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// vaultLoad decrypts the file store: salt(16) | nonce(12) | AES-GCM(JSON).
// A missing file is an empty store.
func vaultLoad(pass string) (map[string]string, error) {
	m := map[string]string{}
	data, err := os.ReadFile(vaultPath)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) < 16+12 {
		return nil, errors.New(vaultPath + ": corrupt")
	}
	gcm, err := vaultKey(pass, data[:16])
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, data[16:28], data[28:], nil)
	if err != nil {
		return nil, errors.New("wrong password for " + vaultPath)
	}
	return m, json.Unmarshal(plain, &m)
}

func vaultSave(pass string, m map[string]string) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	head := make([]byte, 28)
	rand.Read(head)
	gcm, err := vaultKey(pass, head[:16])
	if err != nil {
		return err
	}
	tmp := vaultPath + ".tmp"
	if err := os.WriteFile(tmp, gcm.Seal(head, head[16:28], plain, nil), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, vaultPath)
}

// vaultUnlock checks pass against the file store (or creates it) and keeps
// it for this session.
func vaultUnlock(pass string) error {
	vaultMu.Lock()
	defer vaultMu.Unlock()
	if pass == "" {
		return errors.New("password is required")
	}
	if !vaultExists() {
		if err := vaultSave(pass, map[string]string{}); err != nil {
			return err
		}
	} else if _, err := vaultLoad(pass); err != nil {
		return err
	}
	vaultPass = pass
	return nil
}

// vaultUpdate applies change to the unlocked file store.
func vaultUpdate(change func(m map[string]string)) error {
	vaultMu.Lock()
	defer vaultMu.Unlock()
	if vaultPass == "" {
		return errVaultLocked
	}
	m, err := vaultLoad(vaultPass)
	if err != nil {
		return err
	}
	change(m)
	return vaultSave(vaultPass, m)
}

func secretGet(profile, kind string) (string, error) {
	if keyringOK() {
		return keyring.Get(keyringService, profile+"/"+kind)
	}
	vaultMu.Lock()
	defer vaultMu.Unlock()
	if vaultPass == "" {
		return "", errVaultLocked
	}
	m, err := vaultLoad(vaultPass)
	if err != nil {
		return "", err
	}
	v, ok := m[profile+"/"+kind]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func secretSet(profile, kind, value string) error {
	if keyringOK() {
		return keyring.Set(keyringService, profile+"/"+kind, value)
	}
	return vaultUpdate(func(m map[string]string) { m[profile+"/"+kind] = value })
}

func secretDelete(profile, kind string) {
	if keyringOK() {
		keyring.Delete(keyringService, profile+"/"+kind)
		return
	}
	vaultUpdate(func(m map[string]string) { delete(m, profile+"/"+kind) })
}

// secretsMove follows a profile rename.
func secretsMove(from, to string) {
	for _, k := range secretKinds {
		if v, err := secretGet(from, k); err == nil && secretSet(to, k, v) == nil {
			secretDelete(from, k)
		}
	}
}
