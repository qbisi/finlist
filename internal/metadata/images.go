package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/singleflight"

	"github.com/qbisi/finlist/internal/db"
)

const (
	defaultImageFetchTimeout = 30 * time.Second
	maxImageDownloadBytes    = 25 << 20 // 25 MiB safety cap
	defaultJPEGQuality       = 85
)

// ImageCache manages local disk caching and on-demand proportional resizing for artwork
// fetched from read-only VFS paths or TMDB.
type ImageCache struct {
	imagesDir    string
	resizedDir   string
	imageBaseURL string
	httpClient   *http.Client
	sf           singleflight.Group
}

// NewImageCache initializes an ImageCache rooted at <cacheDir>/images.
func NewImageCache(cacheDir, imageBaseURL string, httpClient *http.Client) (*ImageCache, error) {
	if strings.TrimSpace(cacheDir) == "" {
		return nil, errors.New("cacheDir must not be empty")
	}
	imagesDir := filepath.Join(cacheDir, "images")
	resizedDir := filepath.Join(imagesDir, "resized")
	if err := os.MkdirAll(resizedDir, 0o755); err != nil {
		return nil, fmt.Errorf("create image cache dir: %w", err)
	}
	imgBase := strings.TrimRight(strings.TrimSpace(imageBaseURL), "/")
	if imgBase == "" {
		imgBase = defaultTMDBImageBaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultImageFetchTimeout}
	}
	return &ImageCache{
		imagesDir:    imagesDir,
		resizedDir:   resizedDir,
		imageBaseURL: imgBase,
		httpClient:   httpClient,
	}, nil
}

// TMDBImageURL constructs the full TMDB image URL for a given image type and relative path.
func TMDBImageURL(imageBaseURL, imageType, sourceRef string) string {
	ref := strings.TrimSpace(sourceRef)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	base := strings.TrimRight(strings.TrimSpace(imageBaseURL), "/")
	if base == "" {
		base = defaultTMDBImageBaseURL
	}
	size := tmdbSizeForImageType(imageType)
	return base + "/" + size + "/" + strings.TrimLeft(ref, "/")
}

func tmdbSizeForImageType(imageType string) string {
	switch strings.ToLower(strings.TrimSpace(imageType)) {
	case "backdrop":
		return "w1280"
	case "primary", "thumb", "banner":
		return "w780"
	case "logo":
		return "original"
	default:
		return "original"
	}
}

// EnsureLocal guarantees that the image described by img exists locally on disk under
// <cacheDir>/images/. If already cached, it returns immediately without touching VFS or TMDB.
// Otherwise it fetches the image once and persists it atomically.
func (c *ImageCache) EnsureLocal(
	ctx context.Context,
	img db.Image,
	fetchVFS func(ctx context.Context, vfsPath string) ([]byte, error),
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Fast path: caller already supplied a valid LocalPath on disk.
	if img.LocalPath != "" && fileExistsNonEmpty(img.LocalPath) {
		return img.LocalPath, nil
	}

	targetPath := c.localPathForImage(img)
	if fileExistsNonEmpty(targetPath) {
		return targetPath, nil
	}

	v, err, _ := c.sf.Do("fetch:"+targetPath, func() (any, error) {
		if fileExistsNonEmpty(targetPath) {
			return targetPath, nil
		}

		data, err := c.fetchImageBytes(ctx, img, fetchVFS)
		if err != nil {
			return "", err
		}
		if len(data) == 0 {
			return "", errors.New("fetched image is empty")
		}
		if err := atomicWriteFile(targetPath, data); err != nil {
			return "", fmt.Errorf("persist image %s: %w", targetPath, err)
		}
		return targetPath, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// ServeResized returns image bytes (possibly proportionally resized via CatmullRom and/or
// re-encoded) together with its HTTP Content-Type. Resized variants are cached on disk.
// When no resize is needed and the original format matches, original bytes are returned directly.
// Because pure Go has no WebP encoder, format="webp" cleanly falls back to JPEG (unless the
// source file is already WebP and no resizing is requested).
func (c *ImageCache) ServeResized(
	ctx context.Context,
	localPath string,
	maxWidth, maxHeight, quality int,
	format string,
) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(localPath) == "" {
		return nil, "", errors.New("localPath must not be empty")
	}

	stat, err := os.Stat(localPath)
	if err != nil {
		return nil, "", fmt.Errorf("stat image %s: %w", localPath, err)
	}

	reqFmt := normalizeImageFormat(format)
	if quality <= 0 || quality > 100 {
		quality = defaultJPEGQuality
	}
	needsResize := maxWidth > 0 || maxHeight > 0

	// Fast path when no resize is requested.
	if !needsResize {
		origBytes, err := os.ReadFile(localPath)
		if err != nil {
			return nil, "", fmt.Errorf("read image %s: %w", localPath, err)
		}
		origFmt, origCT := detectImageFormat(origBytes, localPath)
		if reqFmt == "" ||
			reqFmt == origFmt ||
			(reqFmt == "webp" && (origFmt == "webp" || origFmt == "jpeg")) {
			return origBytes, origCT, nil
		}
	}

	targetFmt := resolveTargetEncodeFormat(reqFmt, localPath)
	variantPath := c.variantPath(localPath, stat.Size(), stat.ModTime().UnixNano(), maxWidth, maxHeight, quality, targetFmt)

	if data, err := os.ReadFile(variantPath); err == nil && len(data) > 0 {
		return data, contentTypeForFormat(targetFmt), nil
	}

	type resizedResult struct {
		data        []byte
		contentType string
	}

	v, err, _ := c.sf.Do("resize:"+variantPath, func() (any, error) {
		if data, err := os.ReadFile(variantPath); err == nil && len(data) > 0 {
			return resizedResult{data: data, contentType: contentTypeForFormat(targetFmt)}, nil
		}

		origBytes, err := os.ReadFile(localPath)
		if err != nil {
			return nil, fmt.Errorf("read image %s: %w", localPath, err)
		}
		origFmt, origCT := detectImageFormat(origBytes, localPath)

		srcImg, _, err := image.Decode(bytes.NewReader(origBytes))
		if err != nil {
			return nil, fmt.Errorf("decode image %s: %w", localPath, err)
		}

		srcBounds := srcImg.Bounds()
		srcW, srcH := srcBounds.Dx(), srcBounds.Dy()
		dstW, dstH := fitDimensions(srcW, srcH, maxWidth, maxHeight)

		// No scaling occurred and format already matches -> return original bytes without re-encoding.
		if dstW == srcW && dstH == srcH && origFmt == targetFmt {
			return resizedResult{data: origBytes, contentType: origCT}, nil
		}

		var outImg image.Image = srcImg
		if dstW != srcW || dstH != srcH {
			dstRect := image.Rect(0, 0, dstW, dstH)
			if targetFmt == "png" {
				dst := image.NewNRGBA(dstRect)
				draw.CatmullRom.Scale(dst, dstRect, srcImg, srcBounds, draw.Src, nil)
				outImg = dst
			} else {
				dst := image.NewRGBA(dstRect)
				draw.CatmullRom.Scale(dst, dstRect, srcImg, srcBounds, draw.Src, nil)
				outImg = dst
			}
		}

		var buf bytes.Buffer
		switch targetFmt {
		case "png":
			if err := png.Encode(&buf, outImg); err != nil {
				return nil, fmt.Errorf("encode png: %w", err)
			}
		default:
			if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: quality}); err != nil {
				return nil, fmt.Errorf("encode jpeg: %w", err)
			}
		}

		encoded := buf.Bytes()
		if err := atomicWriteFile(variantPath, encoded); err != nil {
			return nil, fmt.Errorf("write resized cache %s: %w", variantPath, err)
		}
		return resizedResult{data: encoded, contentType: contentTypeForFormat(targetFmt)}, nil
	})
	if err != nil {
		return nil, "", err
	}
	res := v.(resizedResult)
	return res.data, res.contentType, nil
}

// ImageDimensions returns the pixel width and height of a local image file without decoding
// the entire pixel buffer.
func ImageDimensions(localPath string) (width, height int, err error) {
	f, err := os.Open(localPath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, err
	}
	return cfg.Width, cfg.Height, nil
}

func (c *ImageCache) fetchImageBytes(
	ctx context.Context,
	img db.Image,
	fetchVFS func(ctx context.Context, vfsPath string) ([]byte, error),
) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(img.SourceType)) {
	case "vfs":
		if fetchVFS == nil {
			return nil, errors.New("fetchVFS callback is required for vfs image")
		}
		if strings.TrimSpace(img.SourceRef) == "" {
			return nil, errors.New("vfs image source_ref must not be empty")
		}
		return fetchVFS(ctx, img.SourceRef)

	case "tmdb":
		imgURL := TMDBImageURL(c.imageBaseURL, img.ImageType, img.SourceRef)
		if imgURL == "" {
			return nil, errors.New("tmdb image source_ref must not be empty")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
		if err != nil {
			return nil, fmt.Errorf("build image request: %w", err)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetch tmdb image %s: %w", imgURL, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("fetch tmdb image %s: status %d", imgURL, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageDownloadBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read tmdb image %s: %w", imgURL, err)
		}
		if len(data) > maxImageDownloadBytes {
			return nil, fmt.Errorf("tmdb image %s exceeds size limit (%d bytes)", imgURL, maxImageDownloadBytes)
		}
		return data, nil

	default:
		return nil, fmt.Errorf("unsupported image source_type %q", img.SourceType)
	}
}

func (c *ImageCache) localPathForImage(img db.Image) string {
	itemPart := sanitizeFilePart(img.ItemID)
	if itemPart == "" {
		itemPart = "item"
	}
	typePart := sanitizeFilePart(strings.ToLower(img.ImageType))
	if typePart == "" {
		typePart = "primary"
	}
	tagPart := sanitizeFilePart(img.Tag)
	if tagPart == "" {
		sum := sha256.Sum256([]byte(img.SourceType + ":" + img.SourceRef))
		tagPart = hex.EncodeToString(sum[:8])
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(img.SourceRef)))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp":
	default:
		ext = ".jpg"
	}
	name := fmt.Sprintf("%s_%s_%d_%s%s", itemPart, typePart, img.ImageIndex, tagPart, ext)
	return filepath.Join(c.imagesDir, name)
}

func (c *ImageCache) variantPath(localPath string, size, modNano int64, maxW, maxH, quality int, targetFmt string) string {
	key := fmt.Sprintf("%s|%d|%d|%d|%d|%d|%s", localPath, size, modNano, maxW, maxH, quality, targetFmt)
	sum := sha256.Sum256([]byte(key))
	ext := ".jpg"
	if targetFmt == "png" {
		ext = ".png"
	}
	return filepath.Join(c.resizedDir, hex.EncodeToString(sum[:16])+ext)
}

func fitDimensions(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return srcW, srcH
	}
	scale := 1.0
	if maxW > 0 && srcW > maxW {
		if s := float64(maxW) / float64(srcW); s < scale {
			scale = s
		}
	}
	if maxH > 0 && srcH > maxH {
		if s := float64(maxH) / float64(srcH); s < scale {
			scale = s
		}
	}
	if scale >= 1.0 {
		return srcW, srcH
	}
	dstW := max(1, int(math.Round(float64(srcW)*scale)))
	dstH := max(1, int(math.Round(float64(srcH)*scale)))
	return dstW, dstH
}

func normalizeImageFormat(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "jpg", "jpeg":
		return "jpeg"
	case "png":
		return "png"
	case "webp":
		return "webp"
	default:
		return ""
	}
}

func resolveTargetEncodeFormat(reqFmt, localPath string) string {
	switch reqFmt {
	case "png":
		return "png"
	case "jpeg", "webp":
		// Pure Go has no WebP encoder; serve JPEG cleanly.
		return "jpeg"
	default:
		if detectFileFormat(localPath) == "png" {
			return "png"
		}
		return "jpeg"
	}
}

func detectFileFormat(filePath string) string {
	f, err := os.Open(filePath)
	if err == nil {
		var hdr [512]byte
		n, _ := f.Read(hdr[:])
		_ = f.Close()
		if n > 0 {
			fmtName, _ := detectImageFormat(hdr[:n], filePath)
			return fmtName
		}
	}
	fmtName, _ := detectImageFormat(nil, filePath)
	return fmtName
}

func detectImageFormat(data []byte, filePath string) (format, contentType string) {
	ct := http.DetectContentType(data)
	switch ct {
	case "image/png":
		return "png", "image/png"
	case "image/jpeg":
		return "jpeg", "image/jpeg"
	case "image/webp":
		return "webp", "image/webp"
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png":
		return "png", "image/png"
	case ".webp":
		return "webp", "image/webp"
	default:
		return "jpeg", "image/jpeg"
	}
}

func contentTypeForFormat(fmtName string) string {
	switch fmtName {
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

func sanitizeFilePart(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func fileExistsNonEmpty(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

func atomicWriteFile(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-img-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
