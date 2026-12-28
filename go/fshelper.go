package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// ---------- in-zone filesystem helper ----------
//
// `zone-daemon __fshelper` runs inside the zone (through __zone-exec: zone
// netns, uid, Landlock, cgroup) and serves one filesystem request from stdin,
// writing one JSON response to stdout. The socket `fs` op starts it on demand.
// Running the file operations under the zone uid + Landlock is what keeps the
// zone's write isolation intact: the root server must never touch zone files
// directly.

type fsInfo struct {
	Type    string `json:"type"` // file | directory | symlink | other
	Size    int64  `json:"size"`
	MtimeMs int64  `json:"mtime_ms"`
}

type fsEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type fsHelperRequest struct {
	Op      string `json:"op"` // read | write | stat | list | remove | move | mkdir | append | realpath
	Path    string `json:"path"`
	Dest    string `json:"dest,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Length  int64  `json:"length,omitempty"`
	Follow  bool   `json:"follow,omitempty"`
	Data    []byte `json:"data,omitempty"` // base64 in JSON
	Range   bool   `json:"range,omitempty"`
	FollowL bool   `json:"follow_l,omitempty"`
}

type fsHelperResponse struct {
	OK      bool      `json:"ok"`
	ErrCode string    `json:"err_code,omitempty"` // notfound | wrongkind | failed
	Error   string    `json:"error,omitempty"`
	Actual  string    `json:"actual,omitempty"`
	Info    *fsInfo   `json:"info,omitempty"`
	Data    []byte    `json:"data,omitempty"` // base64 in JSON
	Entries []fsEntry `json:"entries,omitempty"`
	Path    string    `json:"path,omitempty"`
}

const (
	fsErrNotFound  = "notfound"
	fsErrWrongKind = "wrongkind"
	fsErrFailed    = "failed"
)

func writeFSLine(w io.Writer, v any) {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	_, _ = w.Write(b)
}

func fsHelperMain() int {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		writeFSLine(os.Stdout, fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()})
		return 0
	}
	var req fsHelperRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeFSLine(os.Stdout, fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()})
		return 0
	}
	resp := fsHelperHandle(&req)
	writeFSLine(os.Stdout, resp)
	return 0
}

func fsErrPath(path string, err error) fsHelperResponse {
	if os.IsNotExist(err) || isNotDir(err) {
		return fsHelperResponse{OK: false, ErrCode: fsErrNotFound, Error: err.Error()}
	}
	return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()}
}

func isNotDir(err error) bool {
	var pe *os.PathError
	if e, ok := err.(*os.PathError); ok {
		pe = e
	} else {
		return false
	}
	return pe.Err == syscall.ENOTDIR
}

func fsFileType(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}

func fsStatInfo(fi os.FileInfo, follow bool) *fsInfo {
	return &fsInfo{
		Type:    fsFileType(fi.Mode()),
		Size:    fi.Size(),
		MtimeMs: fi.ModTime().UnixMilli(),
	}
}

func isZoneReadme(path string) bool {
	home := os.Getenv("HOME")
	if home == "" {
		return false
	}
	clean := filepath.Clean(path)
	return clean == filepath.Join(home, "README.md")
}

func fsHelperHandle(req *fsHelperRequest) fsHelperResponse {
	fail := func(resp fsHelperResponse) fsHelperResponse { return resp }
	switch req.Op {
	case "write", "append", "remove", "move", "mkdir":
		if isZoneReadme(req.Path) || (req.Op == "move" && isZoneReadme(req.Dest)) {
			return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "README.md is read-only; use DEVELOP.md for your notes"}
		}
	}
	switch req.Op {
	case "read":
		var fi os.FileInfo
		var err error
		fi, err = os.Stat(req.Path) // follow final symlink, like the Files contract
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		if req.Range {
			if req.Offset < 0 || req.Length < 0 {
				return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "invalid read range"})
			}
			f, err := os.Open(req.Path)
			if err != nil {
				return fsErrPath(req.Path, err)
			}
			defer f.Close()
			limit := req.Length
			if fi.Size() > 0 && req.Offset+limit > fi.Size() {
				if req.Offset >= fi.Size() {
					limit = 0
				} else {
					limit = fi.Size() - req.Offset
				}
			}
			if limit > 64*1024*1024 {
				return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "read range too large"})
			}
			buf := make([]byte, limit)
			n, rerr := f.ReadAt(buf, req.Offset)
			if rerr != nil && rerr != io.EOF {
				return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: rerr.Error()})
			}
			return fsHelperResponse{OK: true, Info: fsStatInfo(fi, true), Data: buf[:n]}
		}
		if fi.IsDir() {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrWrongKind, Actual: "directory", Error: "is a directory"})
		}
		if fi.Size() > 64*1024*1024 {
			// Match the process-backed default: whole-file reads above the cap fail;
			// callers use ranges for larger files.
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "file too large for whole-file read"})
		}
		data, err := os.ReadFile(req.Path)
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true, Info: fsStatInfo(fi, true), Data: data}
	case "write":
		if err := fsEnsureParent(req.Path); err != nil {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()})
		}
		if err := os.WriteFile(req.Path, req.Data, 0o666); err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true}
	case "append":
		if err := fsEnsureParent(req.Path); err != nil {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()})
		}
		f, err := os.OpenFile(req.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		_, werr := f.Write(req.Data)
		cerr := f.Close()
		if werr != nil {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: werr.Error()})
		}
		if cerr != nil {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: cerr.Error()})
		}
		return fsHelperResponse{OK: true}
	case "stat":
		var fi os.FileInfo
		var err error
		if req.Follow {
			fi, err = os.Stat(req.Path)
		} else {
			fi, err = os.Lstat(req.Path)
		}
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true, Info: fsStatInfo(fi, req.Follow)}
	case "list":
		fi, err := os.Stat(req.Path)
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		if !fi.IsDir() {
			return fail(fsHelperResponse{OK: false, ErrCode: fsErrWrongKind, Actual: fsFileType(fi.Mode()), Error: "not a directory"})
		}
		ents, err := os.ReadDir(req.Path)
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		out := make([]fsEntry, 0, len(ents))
		for _, e := range ents {
			t := "other"
			if e.IsDir() {
				t = "directory"
			} else if e.Type()&os.ModeSymlink != 0 {
				t = "symlink"
			} else if e.Type().IsRegular() {
				t = "file"
			}
			out = append(out, fsEntry{Name: e.Name(), Type: t})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return fsHelperResponse{OK: true, Entries: out}
	case "remove":
		if err := os.RemoveAll(req.Path); err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true}
	case "move":
		if _, err := os.Lstat(req.Path); err != nil {
			return fsErrPath(req.Path, err)
		}
		dest := req.Dest
		if fi, err := os.Lstat(dest); err == nil && fi.IsDir() {
			dest = filepath.Join(dest, filepath.Base(req.Path))
		}
		if err := os.Rename(req.Path, dest); err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true}
	case "mkdir":
		if err := os.MkdirAll(req.Path, 0o777); err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true}
	case "realpath":
		p, err := filepath.EvalSymlinks(req.Path)
		if err != nil {
			return fsErrPath(req.Path, err)
		}
		return fsHelperResponse{OK: true, Path: p}
	default:
		return fail(fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "unknown fs op " + req.Op})
	}
}

func fsEnsureParent(path string) error {
	dir := filepath.Dir(path)
	if dir == "" || dir == "/" || dir == "." {
		return nil
	}
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	return os.MkdirAll(dir, 0o777)
}

var _ = fmt.Sprintf
var _ = base64.StdEncoding
var _ = time.Now
