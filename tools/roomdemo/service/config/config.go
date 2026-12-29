// Package config loads and strictly validates JSON configuration for the service room demo.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-pantheon/roma/tools/formal/client"
)

const maxConfigBytes = 64 << 10

// Config holds the validated configuration for connecting to deployed dev services.
type Config struct {
	AccountURL string
	GateTCP    string
	ClientKey  string
	ServerCert string
	Color      string
	ServerID   int64
	RoomID     int64
	RoomType   int64
}

// Load reads and validates a strict JSON config file without reading environment variables or opening PEM files.
func Load(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, errors.New("invalid config path")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return Config{}, errors.New("invalid config path")
	}
	data, err := readConfigFile(absPath)
	if err != nil {
		return Config{}, err
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		return Config{}, err
	}
	baseDir := filepath.Dir(absPath)
	if !client.ValidAccountURL(cfg.AccountURL) {
		return Config{}, errors.New("invalid account_url")
	}
	if !client.ValidGateTCP(cfg.GateTCP) {
		return Config{}, errors.New("invalid gate_tcp")
	}
	clientKey, ok := resolveConfigPath(baseDir, cfg.ClientKey)
	if !ok {
		return Config{}, errors.New("invalid client_key")
	}
	serverCert, ok := resolveConfigPath(baseDir, cfg.ServerCert)
	if !ok {
		return Config{}, errors.New("invalid server_cert")
	}
	if !validateColor(cfg.Color) {
		return Config{}, errors.New("invalid color")
	}
	cfg.ClientKey = clientKey
	cfg.ServerCert = serverCert
	return cfg, nil
}

func readConfigFile(absPath string) ([]byte, error) {
	f, err := os.Open(filepath.Clean(absPath))
	if err != nil {
		return nil, errors.New("config file unreadable")
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		_ = f.Close()
		return nil, errors.New("config file unreadable")
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.New("config file unreadable")
	}
	if len(data) > maxConfigBytes {
		return nil, errors.New("config file too large")
	}
	if !utf8.Valid(data) {
		return nil, errors.New("invalid config encoding")
	}
	return data, nil
}

// Consume each exact field once. Decoding into a struct alone would allow
// duplicate keys and case-insensitive matches.
func decodeConfig(data []byte) (Config, error) {
	var cfg Config
	fields := map[string]any{
		"account_url": &cfg.AccountURL, "gate_tcp": &cfg.GateTCP,
		"client_key": &cfg.ClientKey, "server_cert": &cfg.ServerCert, "color": &cfg.Color,
		"server_id": &cfg.ServerID, "room_id": &cfg.RoomID, "room_type": &cfg.RoomType,
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return Config{}, errors.New("config root must be an object")
	}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil {
			return Config{}, errors.New("unknown or duplicate config field")
		}
		if err = dec.Decode(fields[key]); err != nil {
			return Config{}, errors.New("invalid config value for " + key)
		}
		delete(fields, key)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return Config{}, errors.New("invalid config json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return Config{}, errors.New("trailing data after config object")
	}
	for key := range fields {
		return Config{}, errors.New("missing config field " + key)
	}
	if cfg.ServerID <= 0 || cfg.RoomID <= 0 || cfg.RoomType <= 0 {
		return Config{}, errors.New("server_id, room_id and room_type must be positive integers")
	}
	return cfg, nil
}

func resolveConfigPath(baseDir, raw string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) == "" || raw == "." || raw == ".." {
		return "", false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	if strings.HasSuffix(raw, "/") || (filepath.Separator != '/' && strings.HasSuffix(raw, string(filepath.Separator))) {
		return "", false
	}
	var resolved string
	if filepath.IsAbs(raw) {
		resolved = filepath.Clean(raw)
	} else {
		resolved = filepath.Clean(filepath.Join(baseDir, raw))
	}
	if !filepath.IsAbs(resolved) {
		return "", false
	}
	base := filepath.Base(resolved)
	if base == "." || base == ".." || base == "/" || base == "" {
		return "", false
	}
	return resolved, true
}

func validateColor(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
