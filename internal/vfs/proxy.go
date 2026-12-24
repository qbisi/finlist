package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var proxyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 64*1024)
		return &buf
	},
}

// defaultProxyClient is tuned for long-lived media streaming:
// no overall Client.Timeout, compression disabled to preserve exact byte ranges,
// and sensitive headers stripped on cross-origin redirects.
var defaultProxyClient = newProxyHTTPClient(nil)

func newProxyHTTPClient(baseTransport http.RoundTripper) *http.Client {
	tr := baseTransport
	if tr == nil {
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			DisableCompression:    true,
		}
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("vfs proxy: stopped after 10 redirects")
			}
			for _, prev := range via {
				if !sameOrigin(prev.URL, req.URL) {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
					req.Header.Del("Proxy-Authorization")
					break
				}
			}
			return nil
		},
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// ContentTypeByExt returns a media-aware MIME type for common video, subtitle,
// metadata, and image extensions, falling back to Go's mime.TypeByExtension.
func ContentTypeByExt(filename string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".mp4":
		return "video/mp4"
	case ".m4v":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".srt":
		return "application/x-subrip"
	case ".vtt":
		return "text/vtt; charset=utf-8"
	case ".ass", ".ssa":
		return "text/x-ssa; charset=utf-8"
	case ".nfo", ".xml":
		return "application/xml; charset=utf-8"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	}
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	return ""
}

func isGenericContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return strings.HasPrefix(ct, "application/octet-stream")
	}
	return mediaType == "application/octet-stream" || mediaType == "binary/octet-stream"
}

func inferContentType(upstreamCT string, link *Link, r *http.Request, respHeader http.Header) string {
	if !isGenericContentType(upstreamCT) {
		return upstreamCT
	}
	if link != nil && !isGenericContentType(link.ContentType) {
		return link.ContentType
	}
	if respHeader != nil {
		if cd := respHeader.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if fn := params["filename"]; fn != "" {
					if mt := ContentTypeByExt(fn); mt != "" {
						return mt
					}
				}
			}
		}
	}
	if link != nil && link.LocalPath != "" {
		if mt := ContentTypeByExt(link.LocalPath); mt != "" {
			return mt
		}
	}
	if r != nil && r.URL != nil {
		if mt := ContentTypeByExt(r.URL.Path); mt != "" {
			return mt
		}
	}
	if link != nil && link.URL != "" {
		if u, err := url.Parse(link.URL); err == nil {
			if mt := ContentTypeByExt(u.Path); mt != "" {
				return mt
			}
		}
	}
	if upstreamCT != "" {
		return upstreamCT
	}
	return "application/octet-stream"
}

// RedirectLink issues a 302 Found redirect to link.URL with strict referrer and cache headers.
func RedirectLink(w http.ResponseWriter, r *http.Request, link *Link) {
	if link == nil || link.URL == "" {
		http.Error(w, "invalid link", http.StatusBadGateway)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, link.URL, http.StatusFound)
}

// ServeLink serves a VFS Link either directly from disk (when link.LocalPath is set)
// or via a transparent RFC 7233 HTTP Range proxy.
func ServeLink(w http.ResponseWriter, r *http.Request, link *Link) error {
	return serveLinkWithClient(w, r, link, defaultProxyClient)
}

func serveLinkWithClient(w http.ResponseWriter, r *http.Request, link *Link, client *http.Client) error {
	if link == nil {
		return errors.New("vfs: nil link")
	}
	if link.LocalPath != "" {
		return serveLocalFile(w, r, link)
	}
	if link.URL == "" {
		return errors.New("vfs: empty link URL")
	}
	if client == nil {
		client = defaultProxyClient
	}

	method := r.Method
	if method != http.MethodHead {
		method = http.MethodGet
	}

	upReq, err := http.NewRequestWithContext(r.Context(), method, link.URL, nil)
	if err != nil {
		return fmt.Errorf("vfs proxy: build request: %w", err)
	}

	for k, vals := range link.Headers {
		for _, v := range vals {
			upReq.Header.Add(k, v)
		}
	}
	if rng := r.Header.Get("Range"); rng != "" {
		upReq.Header.Set("Range", rng)
	}
	if ifRng := r.Header.Get("If-Range"); ifRng != "" {
		upReq.Header.Set("If-Range", ifRng)
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		upReq.Header.Set("If-Modified-Since", ims)
	}
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		upReq.Header.Set("If-None-Match", inm)
	}

	resp, err := client.Do(upReq)
	if err != nil {
		return fmt.Errorf("vfs proxy: upstream request: %w", err)
	}
	defer resp.Body.Close()

	copyHeaderIfPresent := func(name string) {
		if vals := resp.Header.Values(name); len(vals) > 0 {
			w.Header().Del(name)
			for _, v := range vals {
				w.Header().Add(name, v)
			}
		}
	}

	copyHeaderIfPresent("Accept-Ranges")
	copyHeaderIfPresent("Content-Range")
	copyHeaderIfPresent("Content-Length")
	copyHeaderIfPresent("ETag")
	copyHeaderIfPresent("Last-Modified")
	copyHeaderIfPresent("Content-Disposition")
	copyHeaderIfPresent("Cache-Control")

	if w.Header().Get("Accept-Ranges") == "" && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
		w.Header().Set("Accept-Ranges", "bytes")
	}

	ct := inferContentType(resp.Header.Get("Content-Type"), link, r, resp.Header)
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}

	w.WriteHeader(resp.StatusCode)
	if method == http.MethodHead {
		return nil
	}

	bufPtr := proxyBufPool.Get().(*[]byte)
	defer proxyBufPool.Put(bufPtr)
	_, err = io.CopyBuffer(w, resp.Body, *bufPtr)
	return err
}

func serveLocalFile(w http.ResponseWriter, r *http.Request, link *Link) error {
	f, err := os.Open(link.LocalPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return ErrNotFile
	}

	ct := inferContentType("", link, r, nil)
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(w, r, filepath.Base(link.LocalPath), info.ModTime(), f)
	return nil
}

type limitedReadCloser struct {
	r io.Reader
	c io.Closer
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

func (l *limitedReadCloser) Close() error {
	return l.c.Close()
}

// OpenRange opens a byte-range stream [offset, offset+length) from a VFS Link.
// If length < 0, the stream reads from offset through EOF.
// If length == 0, an empty io.ReadCloser is returned.
func OpenRange(ctx context.Context, link *Link, offset, length int64) (io.ReadCloser, error) {
	return openRangeWithClient(ctx, link, offset, length, defaultProxyClient)
}

func openRangeWithClient(ctx context.Context, link *Link, offset, length int64, client *http.Client) (io.ReadCloser, error) {
	if link == nil {
		return nil, errors.New("vfs: nil link")
	}
	if offset < 0 {
		return nil, fmt.Errorf("vfs: negative range offset %d", offset)
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	if link.LocalPath != "" {
		f, err := os.Open(link.LocalPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				_ = f.Close()
				return nil, err
			}
		}
		if length > 0 {
			return &limitedReadCloser{
				r: io.LimitReader(f, length),
				c: f,
			}, nil
		}
		return f, nil
	}

	if link.URL == "" {
		return nil, errors.New("vfs: empty link URL")
	}
	if client == nil {
		client = defaultProxyClient
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("vfs open range: build request: %w", err)
	}
	for k, vals := range link.Headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	rangeRequested := false
	if length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		rangeRequested = true
	} else if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		rangeRequested = true
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vfs open range: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		if length > 0 {
			return &limitedReadCloser{
				r: io.LimitReader(resp.Body, length),
				c: resp.Body,
			}, nil
		}
		return resp.Body, nil
	case http.StatusOK:
		if rangeRequested && offset > 0 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("vfs open range: upstream ignored Range header (HTTP 200 for offset %d)", offset)
		}
		if length > 0 {
			return &limitedReadCloser{
				r: io.LimitReader(resp.Body, length),
				c: resp.Body,
			}, nil
		}
		return resp.Body, nil
	case http.StatusNotFound:
		_ = resp.Body.Close()
		return nil, ErrNotFound
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("vfs open range: upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
}
