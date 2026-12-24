package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Only the publishing machine reads this file. It contains a path, never a seed.
type signingConfig struct {
	PrivateKeyPath string `json:"private_key_path"`
}

func signingKeyPath(explicit, config string) (string, error) {
	path := explicit
	if path == "" {
		path = os.Getenv("MARKET_KEY")
	}
	if path == "" {
		if config == "" {
			config = os.Getenv("MARKET_CONFIG")
		}
		optional := config == ""
		if optional {
			config = "market.local.json"
		}
		data, err := os.ReadFile(config)
		switch {
		case optional && errors.Is(err, os.ErrNotExist):
			path = "~/.config/mytoken-plugins/release-v1.key"
		case err != nil:
			return "", fmt.Errorf("read signing configuration: %w", err)
		default:
			var cfg signingConfig
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || strings.TrimSpace(cfg.PrivateKeyPath) == "" {
				return "", errors.New("invalid signing configuration: expected private_key_path")
			}
			path = cfg.PrivateKeyPath
			if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~/") {
				path = filepath.Join(filepath.Dir(config), path)
			}
		}
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	return filepath.Abs(path)
}

func loadSigningKey(explicit, config, pub string) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	path, err := signingKeyPath(explicit, config)
	if err != nil {
		return nil, nil, err
	}
	raw, err := readHex(path, ed25519.SeedSize)
	if err != nil {
		return nil, nil, err
	}
	secret := ed25519.NewKeyFromSeed(raw)
	pk, err := readHex(pub, ed25519.PublicKeySize)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(pk, secret.Public().(ed25519.PublicKey)) {
		return nil, nil, errors.New("signing key does not match pinned public key")
	}
	return secret, pk, nil
}
