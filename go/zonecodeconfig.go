package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ---------- zonecode.jsonc (zone_daemon) ----------
//
// Zonecode and zone-daemon share one configuration file:
// ~/.config/zonecode/zonecode.jsonc (or zonecode.json), under `zone_daemon`:
//
//   {
//     "zone_daemon": {
//       "http": "10.200.0.1:8080",   // HTTP API listen address ("-" disables; default 10.200.0.1:8080)
//       "token": "auto"              // "auto" = token file in run dir, "off" = no auth, or a fixed token
//     }
//   }
//
// No environment variables are consulted for this (ZONE_DAEMON_HTTP aside, only
// as a fallback when the file has no `http`).

type zoneDaemonConfig struct {
	HTTP  string `json:"http"`
	Token string `json:"token"`
}

func zonecodeConfigPath() string {
	if p := os.Getenv("ZONECODE_CONFIG_FILE"); p != "" {
		return p
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}
	jsonc := filepath.Join(home, ".config", "zonecode", "zonecode.jsonc")
	if _, err := os.Stat(jsonc); err == nil {
		return jsonc
	}
	jsonPath := filepath.Join(home, ".config", "zonecode", "zonecode.json")
	if _, err := os.Stat(jsonPath); err == nil {
		return jsonPath
	}
	return jsonc
}

// stripJSONC removes // and /* */ comments and trailing commas so the file can
// be decoded with encoding/json. It is string-aware.
func stripJSONC(src string) string {
	var out strings.Builder
	inString := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				out.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			i++
			continue
		}
		out.WriteByte(c)
	}
	raw := out.String()
	var cleaned strings.Builder
	inString = false
	escaped = false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			cleaned.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			cleaned.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j < len(raw) && (raw[j] == '}' || raw[j] == ']') {
				continue
			}
		}
		cleaned.WriteByte(c)
	}
	return cleaned.String()
}

func loadZoneDaemonConfig() zoneDaemonConfig {
	path := zonecodeConfigPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return zoneDaemonConfig{}
	}
	var doc struct {
		ZoneDaemon *zoneDaemonConfig `json:"zone_daemon"`
	}
	if err := json.Unmarshal([]byte(stripJSONC(string(raw))), &doc); err != nil || doc.ZoneDaemon == nil {
		return zoneDaemonConfig{}
	}
	return *doc.ZoneDaemon
}
