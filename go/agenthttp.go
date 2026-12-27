package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------- zone agent HTTP/WebSocket front door ----------
//
// The zone agent itself only listens on a Unix socket inside the holder. To let
// a zonecode control plane run outside the pod, the holder also serves HTTP on
// the pod-facing listener and exposes each zone's agent at
//
//   <scheme>://agent.<zone>.sandbox.<domain>/   (WebSocket upgrade)
//
// The pod front door (podProxy) rewrites that Host to
// `agent.<zone>.<zoneDomain>` and forwards to this server, which:
//   - validates the Host names a registered zone,
//   - requires `Authorization: Bearer <token>` (or `?token=`) matching the
//     zone's token,
//   - upgrades to WebSocket and pipes binary frames to/from the zone's agent
//     unix socket unchanged (the agent speaks the worker wire protocol).
//
// Frames on the WebSocket are the same 4-byte big-endian length-prefixed JSON
// messages the agent already uses over its Unix socket: the bridge copies
// bytes in both directions without understanding them.

const agentHTTPAddrDefault = "10.200.0.1:8080"

// agentTokenPath is the per-zone bearer token file (0600). A missing file is
// created with 32 random bytes on first use.
func agentTokenPath(zone string) string {
	return filepath.Join(agentSocketDir(), zone+".token")
}

func loadOrCreateAgentToken(zone string) (string, error) {
	path := agentTokenPath(zone)
	if b, err := os.ReadFile(path); err == nil {
		t := strings.TrimSpace(string(b))
		if t != "" {
			return t, nil
		}
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// loadAgentToken returns the configured token for a zone, or "" when tokens
// are not enabled (ZONE_AGENT_TOKEN=off). Default: enabled.
func loadAgentToken(zone string) string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ZONE_AGENT_TOKEN")), "off") {
		return ""
	}
	if v := strings.TrimSpace(os.Getenv("ZONE_AGENT_TOKEN")); v != "" && v != "off" && !strings.EqualFold(v, "auto") {
		return v
	}
	t, err := loadOrCreateAgentToken(zone)
	if err != nil {
		logf("WARN: zone %s: agent token: %v", zone, err)
		return ""
	}
	return t
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if t := r.URL.Query().Get("token"); t != "" {
		return t
	}
	return ""
}

func tokenMatches(expected, got string) bool {
	if expected == "" {
		return true
	}
	if len(got) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(got)) == 1
}

// agentHTTPProxy returns the holder-side HTTP handler for agent WebSocket
// requests addressed as `agent.<zone>.<zoneDomain>` (or any host whose first
// label is "agent" and second label is a registered zone).
func (d *Daemon) agentHTTPProxy() http.Handler {
	domain := "." + zoneDomain()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := strings.ToLower(hostOnly(r.Host))
		if !strings.HasSuffix(h, domain) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		label := strings.TrimSuffix(h, domain)
		zone, ok := strings.CutPrefix(label, "agent.")
		if !ok || !validZoneName(zone) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		if d.zones.Get(zone) == nil {
			http.Error(w, "Not Found: unknown zone", http.StatusNotFound)
			return
		}
		if !agentEnabledFor(zone) {
			http.Error(w, "Not Found: zone has no agent", http.StatusNotFound)
			return
		}
		token := loadAgentToken(zone)
		if !tokenMatches(token, bearerToken(r)) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="zone-agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "Upgrade Required: connect with WebSocket", http.StatusUpgradeRequired)
			return
		}
		upstream, err := net.DialTimeout("unix", agentSocketPath(zone), 5*time.Second)
		if err != nil {
			http.Error(w, "Bad Gateway: "+err.Error(), http.StatusBadGateway)
			return
		}
		if err := bridgeWebSocket(w, r, upstream); err != nil {
			_ = upstream.Close()
			logf("zone %s: agent ws: %v", zone, err)
		}
	})
}

// bridgeWebSocket performs the server side of an RFC 6455 upgrade and then
// copies binary frames between the HTTP connection and upstream (the agent
// unix socket, which carries length-prefixed JSON). We implement the minimal
// framing needed here instead of pulling a WebSocket dependency into the
// holder binary.
func bridgeWebSocket(w http.ResponseWriter, r *http.Request, upstream net.Conn) error {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket unsupported", http.StatusInternalServerError)
		return fmt.Errorf("hijack unsupported")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return fmt.Errorf("missing Sec-WebSocket-Key")
	}
	accept := wsAccept(key)
	conn, rw, err := hj.Hijack()
	if err != nil {
		return err
	}
	defer conn.Close()
	defer upstream.Close()
	// Raw handshake response (no subprotocol: the wire is opaque frames).
	_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	if err != nil {
		return err
	}
	if err := rw.Flush(); err != nil {
		return err
	}

	// upstream -> client: every chunk from the agent socket becomes one binary
	// WebSocket frame (masked=false, FIN=1).
	go func() {
		buf := make([]byte, 64*1024)
		for {
			n, rerr := upstream.Read(buf)
			if n > 0 {
				if werr := wsWriteFrame(conn, 0x2, buf[:n]); werr != nil {
					_ = conn.Close()
					return
				}
			}
			if rerr != nil {
				_ = conn.Close()
				return
			}
		}
	}()

	// client -> upstream: unmask binary/text frames and write the payload bytes
	// unchanged to the agent socket. Ping/pong/close are handled minimally.
	reader := rw.Reader
	for {
		op, payload, err := wsReadFrame(reader)
		if err != nil {
			_ = conn.Close()
			return nil
		}
		switch op {
		case 0x2, 0x0: // binary / continuation
			if len(payload) > 0 {
				if _, werr := upstream.Write(payload); werr != nil {
					return werr
				}
			}
		case 0x1: // text (accept but treat as bytes; the protocol is JSON bytes)
			if len(payload) > 0 {
				if _, werr := upstream.Write(payload); werr != nil {
					return werr
				}
			}
		case 0x8: // close
			_ = wsWriteFrame(conn, 0x8, nil)
			return nil
		case 0x9: // ping -> pong
			_ = wsWriteFrame(conn, 0xA, payload)
		case 0xA: // pong: ignore
		}
	}
}

func wsAccept(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// wsReadFrame reads one client (masked) frame. It returns the opcode and the
// unmasked payload. Fragmentation is not expected for our JSON frames but the
// continuation opcode is handled by the caller.
func wsReadFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	fin := hdr[0]&0x80 != 0
	op := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(ext[0])<<8 | uint64(ext[1])
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = 0
		for _, b := range ext {
			length = length<<8 | uint64(b)
		}
	}
	if length > 160*1024*1024 {
		return 0, nil, fmt.Errorf("frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	if !fin {
		// Reassemble continuation frames into one payload.
		rest, err := readContinuations(r)
		if err != nil {
			return 0, nil, err
		}
		payload = append(payload, rest...)
	}
	return op, payload, nil
}

func readContinuations(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(ext[0])<<8 | uint64(ext[1])
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return nil, err
			}
			length = 0
			for _, b := range ext {
				length = length<<8 | uint64(b)
			}
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return nil, err
			}
		}
		chunk := make([]byte, length)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return nil, err
		}
		if masked {
			for i := range chunk {
				chunk[i] ^= mask[i%4]
			}
		}
		out = append(out, chunk...)
		if fin {
			return out, nil
		}
	}
}

func wsWriteFrame(w io.Writer, op byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|op) // FIN=1
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// agentHTTPMain is the holder-side listener for the agent WebSocket front
// door. It shares the holder netns (10.200.0.1) so the pod front door can
// reach it over the zone bridge.
func (d *Daemon) startAgentHTTP() {
	addr := os.Getenv("ZONE_AGENT_HTTP")
	if addr == "" {
		addr = agentHTTPAddrDefault
	}
	srv := &http.Server{Addr: addr, Handler: d.agentHTTPProxy()}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("ERROR: agent http: %v", err)
		}
	}()
}
