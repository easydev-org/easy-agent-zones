package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ---------- zonecode.jsonc (zone_agents) ----------
//
// Zone agent settings live in the global zonecode config file
// (~/.config/zonecode/zonecode.jsonc) under the `zone_agents` key, not in
// environment variables:
//
//   {
//     "zone_agents": {
//       "enabled": true,                 // true = every zone, or ["zone001", "web"]
//       "dir": "/root/zones/agents",     // socket + token directory
//       "http": "10.200.0.1:8080",       // holder HTTP/WS front door ("" = default, "-" = off)
//       "token": "auto"                  // "auto" (per-zone file), "off", or a fixed token
//     }
//   }
//
// The daemon re-reads this file on demand so edits take effect without a
// restart (new agents pick up changes on the next zone start).

type zoneAgentsConfig struct {
	Enabled any               `json:"enabled"`
	Dir     string            `json:"dir"`
	HTTP    string            `json:"http"`
	Token   string            `json:"token"`
	URL     string            `json:"url"`
	Agents  map[string]string `json:"agents"`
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
	// Remove trailing commas before } or ].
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

func loadZoneAgentsConfig() zoneAgentsConfig {
	path := zonecodeConfigPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return zoneAgentsConfig{}
	}
	var doc struct {
		ZoneAgents *zoneAgentsConfig `json:"zone_agents"`
	}
	if err := json.Unmarshal([]byte(stripJSONC(string(raw))), &doc); err != nil || doc.ZoneAgents == nil {
		return zoneAgentsConfig{}
	}
	return *doc.ZoneAgents
}

func agentEnabledFor(zone string) bool {
	cfg := loadZoneAgentsConfig()
	switch v := cfg.Enabled.(type) {
	case bool:
		return v
	case string:
		s := strings.TrimSpace(v)
		if s == "1" || s == "true" || s == "all" || s == "*" {
			return true
		}
		for _, name := range strings.Split(s, ",") {
			if strings.TrimSpace(name) == zone {
				return true
			}
		}
		return false
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) == zone {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func agentSocketDir() string {
	if dir := strings.TrimSpace(loadZoneAgentsConfig().Dir); dir != "" {
		return dir
	}
	return filepath.Join(zonesRoot, "agents")
}

func agentHTTPListenAddr() string {
	cfg := strings.TrimSpace(loadZoneAgentsConfig().HTTP)
	if cfg == "-" {
		return "-"
	}
	if cfg != "" {
		return cfg
	}
	return agentHTTPAddrDefault
}

// agentFixedToken returns the configured fixed token, "" for per-zone token
// files (auto), or "off" to disable authentication.
func agentTokenMode() string {
	t := strings.TrimSpace(loadZoneAgentsConfig().Token)
	if t == "" || strings.EqualFold(t, "auto") {
		return ""
	}
	return t
}
