package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// HTTPRangeSource implements Source over HTTP using RFC 7233 byte-range requests.
type HTTPRangeSource struct {
	ctx     context.Context
	client  *http.Client
	url     string
	size    int64
	headers http.Header
}

// NewHTTPRangeSource creates a Source backed by HTTP Range requests against rawURL.
// If ctx is nil, context.Background() is used. If client is nil, http.DefaultClient is used.
func NewHTTPRangeSource(ctx context.Context, client *http.Client, rawURL string, size int64, headers http.Header) (*HTTPRangeSource, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("empty HTTP range source URL")
	}
	if size < 0 {
		return nil, fmt.Errorf("negative HTTP range source size %d", size)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = http.DefaultClient
	}
	var cloned http.Header
	if headers != nil {
		cloned = headers.Clone()
	}
	return &HTTPRangeSource{
		ctx:     ctx,
		client:  client,
		url:     rawURL,
		size:    size,
		headers: cloned,
	}, nil
}

// Size returns the logical size of the remote resource.
func (s *HTTPRangeSource) Size() int64 { return s.size }

// ReadAt fetches the requested byte range via HTTP GET with Range: bytes=start-end
// and strictly validates a 206 Partial Content response.
func (s *HTTPRangeSource) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, errors.New("negative read offset")
	}
	if off >= s.size {
		return 0, io.EOF
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}

	want := int64(len(p))
	if remain := s.size - off; want > remain {
		want = remain
	}
	end := off + want - 1

	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return 0, fmt.Errorf("create HTTP range request: %w", err)
	}
	for k, vals := range s.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))

	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		return 0, fmt.Errorf("unexpected HTTP status %d for range bytes=%d-%d (want 206)", resp.StatusCode, off, end)
	}
	if cr := strings.TrimSpace(resp.Header.Get("Content-Range")); cr != "" {
		if err := validateContentRange(cr, off, end); err != nil {
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
			return 0, err
		}
	}

	n, err := io.ReadFull(resp.Body, p[:want])
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return n, fmt.Errorf("short HTTP range body for bytes=%d-%d: got %d/%d bytes: %w", off, end, n, want, io.ErrUnexpectedEOF)
		}
		return n, err
	}
	if int64(n) < int64(len(p)) {
		return n, io.EOF
	}
	return n, nil
}

func validateContentRange(header string, wantStart, wantEnd int64) error {
	const prefix = "bytes "
	if !strings.HasPrefix(strings.ToLower(header), prefix) {
		return fmt.Errorf("invalid Content-Range header %q", header)
	}
	spec := header[len(prefix):]
	rangePart, _, ok := strings.Cut(spec, "/")
	if !ok {
		return fmt.Errorf("invalid Content-Range header %q", header)
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return fmt.Errorf("invalid Content-Range header %q", header)
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Content-Range start in %q: %w", header, err)
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Content-Range end in %q: %w", header, err)
	}
	if start != wantStart || end < wantStart || end < wantEnd {
		return fmt.Errorf("mismatched Content-Range %q (want bytes=%d-%d)", header, wantStart, wantEnd)
	}
	return nil
}

// FileSource adapts an *os.File to Source.
type FileSource struct {
	file *os.File
	size int64
}

// NewFileSource wraps an open *os.File as a Source.
func NewFileSource(f *os.File) (*FileSource, error) {
	if f == nil {
		return nil, errors.New("nil file")
	}
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file source: %w", err)
	}
	return &FileSource{file: f, size: info.Size()}, nil
}

// Size returns the file size in bytes.
func (s *FileSource) Size() int64 { return s.size }

// ReadAt delegates to the underlying *os.File.
func (s *FileSource) ReadAt(p []byte, off int64) (int, error) {
	return s.file.ReadAt(p, off)
}

// Close closes the underlying *os.File.
func (s *FileSource) Close() error {
	return s.file.Close()
}
