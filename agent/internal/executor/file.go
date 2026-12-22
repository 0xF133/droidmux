package executor

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

const (
	maxFileChunkBytes = 4 * 1024 * 1024
	maxFilePutBytes   = 8 * 1024 * 1024
)

func clampFileChunk(n int) int {
	if n <= 0 {
		return defaultMaxBytes
	}
	if n > maxFileChunkBytes {
		return maxFileChunkBytes
	}
	return n
}

type fileGetHandler struct{}

type fileGetParams struct {
	Path     string `json:"path"`
	Offset   int64  `json:"offset,omitempty"`
	MaxBytes int    `json:"max_bytes,omitempty"`
}

type fileGetResult struct {
	Path    string `json:"path"`
	Offset  int64  `json:"offset"`
	Size    int64  `json:"size"`
	DataB64 string `json:"data_b64"`
	EOF     bool   `json:"eof"`
	SHA256  string `json:"sha256"`
}

func (fileGetHandler) Handle(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p fileGetParams
	if err := json.Unmarshal(params, &p); err != nil || p.Path == "" {
		return nil, errors.New(`invalid params: {"path":"..."} required`)
	}
	if p.Offset < 0 {
		return nil, errors.New("offset must be >= 0")
	}
	limit := clampFileChunk(p.MaxBytes)
	f, err := os.Open(p.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &Error{Code: "E_NOT_FOUND", Message: err.Error(), Data: json.RawMessage(`{}`)}
		}
		return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
	}
	if st.IsDir() {
		return nil, &Error{Code: "E_IO", Message: "path is a directory", Data: json.RawMessage(`{}`)}
	}
	if _, err := f.Seek(p.Offset, 0); err != nil {
		return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
	}
	// Allocate only the bytes that can actually be returned.
	want := limit
	if remaining := st.Size() - p.Offset; remaining < int64(want) {
		want = int(max(remaining, 0))
	}
	buf := make([]byte, want)
	n := 0
	if want > 0 {
		var err error
		n, err = f.Read(buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
		}
	}
	buf = buf[:n]
	// Nudge at most limit bytes; a short read means the file ended or we hit
	// the requested window. Next offset is offset+n for chunked reads.
	eof := p.Offset+int64(n) >= st.Size()
	sum := sha256.Sum256(buf)
	out, err := json.Marshal(fileGetResult{
		Path:    p.Path,
		Offset:  p.Offset,
		Size:    st.Size(),
		DataB64: base64.StdEncoding.EncodeToString(buf),
		EOF:     eof,
		SHA256:  hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type filePutHandler struct{}

type filePutParams struct {
	Path      string `json:"path"`
	DataB64   string `json:"data_b64"`
	Append    bool   `json:"append,omitempty"`
	Mode      string `json:"mode,omitempty"`
	CreateDir bool   `json:"create_dir,omitempty"`
}

type filePutResult struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
	SHA256 string `json:"sha256"`
}

func (filePutHandler) Handle(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p filePutParams
	if err := json.Unmarshal(params, &p); err != nil || p.Path == "" {
		return nil, errors.New(`invalid params: {"path":"...","data_b64":"..."} required`)
	}
	data, err := base64.StdEncoding.DecodeString(p.DataB64)
	if err != nil {
		return nil, fmt.Errorf("invalid data_b64: %w", err)
	}
	if len(data) > maxFilePutBytes {
		return nil, &Error{Code: "E_TOO_LARGE", Message: "file chunk exceeds limit", Data: json.RawMessage(`{}`)}
	}
	if p.CreateDir {
		if err := os.MkdirAll(filepath.Dir(p.Path), 0o700); err != nil {
			return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
		}
	}
	mode := os.FileMode(0o600)
	if p.Mode != "" {
		m, err := strconv.ParseUint(p.Mode, 8, 32)
		if err != nil {
			return nil, errors.New("invalid mode")
		}
		mode = os.FileMode(m)
	}
	flags := os.O_CREATE | os.O_WRONLY
	startOffset := int64(0)
	if p.Append {
		if st, err := os.Stat(p.Path); err == nil {
			startOffset = st.Size()
		}
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(p.Path, flags, mode)
	if err != nil {
		return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return nil, &Error{Code: "E_IO", Message: werr.Error(), Data: json.RawMessage(`{}`)}
	}
	if cerr != nil {
		return nil, &Error{Code: "E_IO", Message: cerr.Error(), Data: json.RawMessage(`{}`)}
	}
	st, err := os.Stat(p.Path)
	if err != nil {
		return nil, &Error{Code: "E_IO", Message: err.Error(), Data: json.RawMessage(`{}`)}
	}
	sum := sha256.Sum256(data)
	out, err := json.Marshal(filePutResult{
		Path:   p.Path,
		Size:   st.Size(),
		Offset: startOffset,
		SHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
