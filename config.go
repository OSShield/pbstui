package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// Profile is one PBS server connection. Secrets (token secret, password,
// key passphrases) live in the OS keyring, never in the config file.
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

func secretGet(profile, kind string) (string, error) {
	return keyring.Get(keyringService, profile+"/"+kind)
}

func secretSet(profile, kind, value string) error {
	return keyring.Set(keyringService, profile+"/"+kind, value)
}

func secretDelete(profile, kind string) { keyring.Delete(keyringService, profile+"/"+kind) }

// secretsMove follows a profile rename.
func secretsMove(from, to string) {
	for _, k := range secretKinds {
		if v, err := secretGet(from, k); err == nil && secretSet(to, k, v) == nil {
			secretDelete(from, k)
		}
	}
}
