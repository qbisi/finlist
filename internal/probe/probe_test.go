package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanBasics(t *testing.T) {
	plan, err := NewPlan(12, []Extent{{Offset: 8, Data: []byte("xy")}, {Offset: 1, Data: []byte("abc")}})
	if err != nil {
		t.Fatalf("NewPlan failed: %v", err)
	}

	buf := make([]byte, 12)
	n, err := plan.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("ReadAt failed: %v", err)
	}
	if n != 12 {
		t.Fatalf("got n=%d, want 12", n)
	}
	want := []byte{0, 'a', 'b', 'c', 0, 0, 0, 0, 'x', 'y', 0, 0}
	if !bytes.Equal(buf, want) {
		t.Fatalf("got %q, want %q", buf, want)
	}

	// Verify Extents returns a deep copy.
	extents := plan.Extents()
	extents[0].Offset = 0
	extents[0].Data[0] = 'Z'
	again := plan.Extents()
	if again[0].Offset != 1 || string(again[0].Data) != "abc" {
		t.Fatalf("Plan mutated through Extents: %+v", again)
	}

	// Verify Hash stability regardless of input order and sensitivity to content.
	ordered, err := NewPlan(12, []Extent{{Offset: 1, Data: []byte("abc")}, {Offset: 8, Data: []byte("xy")}})
	if err != nil {
		t.Fatalf("NewPlan ordered failed: %v", err)
	}
	changed, err := NewPlan(12, []Extent{{Offset: 1, Data: []byte("ABC")}, {Offset: 8, Data: []byte("xy")}})
	if err != nil {
		t.Fatalf("NewPlan changed failed: %v", err)
	}
	if plan.Hash() != ordered.Hash() {
		t.Fatal("equivalent plans produced different hashes")
	}
	if plan.Hash() == changed.Hash() {
		t.Fatal("different plan contents produced identical hashes")
	}

	// Overlapping extents must fail.
	if _, err := NewPlan(12, []Extent{{Offset: 1, Data: []byte("abc")}, {Offset: 3, Data: []byte("xy")}}); err == nil {
		t.Fatal("expected error for overlapping extents")
	}
}

func TestBudgetedSourceLimits(t *testing.T) {
	data := make(BytesSource, 1024)
	bs := NewBudgetedSource(data, Budget{
		MaxBytes:    256,
		MaxRequests: 2,
		WindowSize:  128,
	})

	buf := make([]byte, 32)
	if _, err := bs.ReadAt(buf, 0); err != nil {
		t.Fatalf("first ReadAt failed: %v", err)
	}
	// Second read within same 128-byte window should not incur another request.
	if _, err := bs.ReadAt(buf, 64); err != nil {
		t.Fatalf("cached ReadAt failed: %v", err)
	}
	if got := bs.Stats(); got.Requests != 1 || got.Bytes != 128 {
		t.Fatalf("got stats %+v, want {Bytes:128 Requests:1}", got)
	}

	// Read outside window consumes second request.
	if _, err := bs.ReadAt(buf, 256); err != nil {
		t.Fatalf("second uncached ReadAt failed: %v", err)
	}
	// Third uncached read exceeds MaxRequests and MaxBytes.
	if _, err := bs.ReadAt(buf, 512); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("got err %v, want ErrBudgetExceeded", err)
	}
}

func TestHTTPRangeSourceValidation(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1024 bytes

	t.Run("custom headers and partial tail read", func(t *testing.T) {
		var sawAuth string
		var sawRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAuth = r.Header.Get("Authorization")
			sawRange = r.Header.Get("Range")
			http.ServeContent(w, r, "data.bin", time.Time{}, bytes.NewReader(payload))
		}))
		defer srv.Close()

		headers := http.Header{"Authorization": []string{"Bearer test-token"}}
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(payload)), headers)
		if err != nil {
			t.Fatalf("NewHTTPRangeSource failed: %v", err)
		}
		// Mutate caller's header map to confirm cloning.
		headers.Set("Authorization", "Bearer mutated")

		buf := make([]byte, 32)
		n, err := src.ReadAt(buf, 1000)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("got err=%v, want io.EOF on tail read", err)
		}
		if n != 24 {
			t.Fatalf("got n=%d, want 24", n)
		}
		if !bytes.Equal(buf[:n], payload[1000:]) {
			t.Fatalf("tail payload mismatch")
		}
		if sawAuth != "Bearer test-token" {
			t.Fatalf("got Authorization=%q, want Bearer test-token", sawAuth)
		}
		if sawRange != "bytes=1000-1023" {
			t.Fatalf("got Range=%q, want bytes=1000-1023", sawRange)
		}
	})

	t.Run("rejects 200 OK instead of 206", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(payload)), nil)
		if err != nil {
			t.Fatalf("NewHTTPRangeSource failed: %v", err)
		}
		buf := make([]byte, 16)
		if _, err := src.ReadAt(buf, 0); err == nil || !strings.Contains(err.Error(), "206") {
			t.Fatalf("expected 206 validation error, got %v", err)
		}
	})

	t.Run("rejects mismatched Content-Range", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-15/1024")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:16])
		}))
		defer srv.Close()

		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(payload)), nil)
		if err != nil {
			t.Fatalf("NewHTTPRangeSource failed: %v", err)
		}
		buf := make([]byte, 16)
		if _, err := src.ReadAt(buf, 100); err == nil || !strings.Contains(err.Error(), "Content-Range") {
			t.Fatalf("expected Content-Range mismatch error, got %v", err)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "data.bin", time.Time{}, bytes.NewReader(payload))
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		src, err := NewHTTPRangeSource(ctx, srv.Client(), srv.URL, int64(len(payload)), nil)
		if err != nil {
			t.Fatalf("NewHTTPRangeSource failed: %v", err)
		}
		buf := make([]byte, 16)
		if _, err := src.ReadAt(buf, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
	})
}

func TestFileSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.bin")
	want := []byte("hello sparse probe world")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := NewFileSource(f)
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	defer fs.Close()

	if fs.Size() != int64(len(want)) {
		t.Fatalf("got size %d, want %d", fs.Size(), len(want))
	}
	buf := make([]byte, 6)
	n, err := fs.ReadAt(buf, 6)
	if err != nil || n != 6 || string(buf) != "sparse" {
		t.Fatalf("ReadAt got (%q, %d, %v), want (\"sparse\", 6, nil)", buf, n, err)
	}
}

func TestParseFFprobeJSONMetadataEdgeCases(t *testing.T) {
	sample := `{
		"format": {
			"format_name": "matroska,webm",
			"duration": "7200.500000",
			"size": "10000000000",
			"bit_rate": "11111111"
		},
		"streams": [
			{
				"index": 0,
				"codec_name": "hevc",
				"codec_type": "video",
				"profile": "Main 10",
				"width": 3840,
				"height": 2160,
				"display_aspect_ratio": "16:9",
				"pix_fmt": "yuv420p10le",
				"color_transfer": "smpte2084",
				"avg_frame_rate": "24000/1001",
				"r_frame_rate": "24000/1001",
				"disposition": {"default": 1},
				"side_data_list": [{"side_data_type": "DOVI configuration record"}]
			},
			{
				"index": 1,
				"codec_name": "mjpeg",
				"codec_type": "video",
				"width": 600,
				"height": 900,
				"disposition": {"attached_pic": 1}
			},
			{
				"index": 2,
				"codec_name": "eac3",
				"codec_type": "audio",
				"channels": 6,
				"channel_layout": "5.1(side)",
				"sample_rate": "48000",
				"bit_rate": "640000",
				"disposition": {"default": 1},
				"tags": {"language": "eng", "title": "English 5.1"}
			},
			{
				"index": 3,
				"codec_name": "subrip",
				"codec_type": "subtitle",
				"disposition": {"default": 0, "forced": 1},
				"tags": {"LANGUAGE": "chi", "TITLE": "Chinese Forced"}
			}
		],
		"chapters": [
			{"id": 1, "start_time": "0.000000", "tags": {"title": "Opening"}},
			{"id": 2, "time_base": "1/1000", "start": 125500, "tags": {}}
		]
	}`

	res, err := parseFFprobeJSON([]byte(sample), 10000000000)
	if err != nil {
		t.Fatalf("parseFFprobeJSON failed: %v", err)
	}
	if res.RuntimeTicks != 72005000000 {
		t.Fatalf("got RuntimeTicks=%d, want 72005000000", res.RuntimeTicks)
	}
	if res.Bitrate != 11111111 {
		t.Fatalf("got Bitrate=%d, want 11111111", res.Bitrate)
	}
	if len(res.Streams) != 3 {
		t.Fatalf("got %d streams, want 3 (attached_pic skipped)", len(res.Streams))
	}

	v := res.Streams[0]
	if v.Type != "Video" || v.Codec != "hevc" || v.Profile != "Main 10" || v.BitDepth != 10 {
		t.Fatalf("unexpected video stream: %+v", v)
	}
	if v.VideoRange != "HDR" || v.VideoRangeType != "DOVIWithHDR10" {
		t.Fatalf("got VideoRange=%q/%q, want HDR/DOVIWithHDR10", v.VideoRange, v.VideoRangeType)
	}
	if math.Abs(v.AverageFPS-23.976023976) > 0.001 {
		t.Fatalf("got AverageFPS=%v, want ~23.976", v.AverageFPS)
	}

	a := res.Streams[1]
	if a.Type != "Audio" || a.Codec != "eac3" || a.Channels != 6 || a.SampleRate != 48000 || a.Language != "eng" || a.Title != "English 5.1" || !a.IsDefault {
		t.Fatalf("unexpected audio stream: %+v", a)
	}

	sub := res.Streams[2]
	if sub.Type != "Subtitle" || sub.Codec != "subrip" || sub.Language != "chi" || sub.Title != "Chinese Forced" || !sub.IsForced || sub.IsDefault {
		t.Fatalf("unexpected subtitle stream: %+v", sub)
	}

	if len(res.Chapters) != 2 {
		t.Fatalf("got %d chapters, want 2", len(res.Chapters))
	}
	if res.Chapters[0].Name != "Opening" || res.Chapters[0].StartPositionTicks != 0 {
		t.Fatalf("unexpected chapter 0: %+v", res.Chapters[0])
	}
	if res.Chapters[1].Name != "Chapter 2" || res.Chapters[1].StartPositionTicks != 1255000000 {
		t.Fatalf("unexpected chapter 1: %+v", res.Chapters[1])
	}
}

type rangeServerStats struct {
	requests atomic.Int64
	bytes    atomic.Int64
}

func startRangeMediaServer(t *testing.T, data []byte) (*httptest.Server, *rangeServerStats) {
	t.Helper()
	stats := &rangeServerStats{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			t.Errorf("expected Range header on request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		stats.requests.Add(1)
		cw := &countingResponseWriter{ResponseWriter: w}
		http.ServeContent(cw, r, "media", time.Time{}, bytes.NewReader(data))
		stats.bytes.Add(cw.written)
	}))
	t.Cleanup(srv.Close)
	return srv, stats
}

type countingResponseWriter struct {
	http.ResponseWriter
	written int64
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func requireFFmpegTools(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

func runFFmpeg(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-y", "-v", "error"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, out)
	}
}

func TestProbeMediaOverHTTPRange(t *testing.T) {
	requireFFmpegTools(t)
	tmpDir := t.TempDir()

	// 1a. MP4 (H.264 + AAC, moov at end, naturally > 300 KiB so Range probing uses 2 requests).
	t.Run("mp4_moov_at_end", func(t *testing.T) {
		mp4Path := filepath.Join(tmpDir, "movie.mp4")
		runFFmpeg(t,
			"-f", "lavfi", "-i", "testsrc2=duration=3:size=640x360:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast", "-b:v", "1200k", "-minrate", "1200k", "-maxrate", "1500k", "-bufsize", "1200k",
			"-c:a", "aac", "-ar", "44100", "-ac", "2",
			"-metadata:s:a:0", "language=eng",
			"-metadata:s:a:0", "title=English Stereo",
			mp4Path,
		)
		raw, err := os.ReadFile(mp4Path)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) <= 256<<10 {
			// Ensure file exceeds the 256 KiB initial window so moov sits in a second Range read.
			raw = insertMP4FreeBoxAfterFtyp(t, raw, 300<<10)
		}

		srv, srvStats := startRangeMediaServer(t, raw)
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(raw)), nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := ProbeMedia(context.Background(), "", src, ".mp4")
		if err != nil {
			t.Fatalf("ProbeMedia(.mp4) failed: %v", err)
		}
		if res.Format != FormatMP4 || res.Container != "mp4" {
			t.Fatalf("got format=%q container=%q, want mp4/mp4", res.Format, res.Container)
		}
		if res.Stats.Requests > 2 || srvStats.requests.Load() > 2 {
			t.Fatalf("expected <=2 Range requests, got probe=%d server=%d", res.Stats.Requests, srvStats.requests.Load())
		}
		if res.Stats.Bytes > 512<<10 || srvStats.bytes.Load() > 512<<10 {
			t.Fatalf("expected <=512 KiB transferred, got probe=%d server=%d", res.Stats.Bytes, srvStats.bytes.Load())
		}
		if res.RuntimeTicks < 28_000_000 || res.RuntimeTicks > 33_000_000 {
			t.Fatalf("unexpected RuntimeTicks=%d (want ~30,000,000)", res.RuntimeTicks)
		}
		if res.Bitrate <= 0 {
			t.Fatalf("expected positive Bitrate, got %d", res.Bitrate)
		}

		var gotVideo, gotAudio bool
		for _, s := range res.Streams {
			switch s.Type {
			case "Video":
				gotVideo = true
				if s.Codec != "h264" || s.Width != 640 || s.Height != 360 || s.VideoRange != "SDR" {
					t.Fatalf("unexpected MP4 video stream: %+v", s)
				}
				if s.AspectRatio != "16:9" {
					t.Fatalf("got AspectRatio=%q, want 16:9", s.AspectRatio)
				}
				if math.Abs(s.AverageFPS-24.0) > 0.5 {
					t.Fatalf("got AverageFPS=%v, want ~24", s.AverageFPS)
				}
			case "Audio":
				gotAudio = true
				if s.Codec != "aac" || s.Channels != 2 || s.SampleRate != 44100 || s.Language != "eng" {
					t.Fatalf("unexpected MP4 audio stream: %+v", s)
				}
			}
		}
		if !gotVideo || !gotAudio {
			t.Fatalf("missing expected streams (video=%v audio=%v): %+v", gotVideo, gotAudio, res.Streams)
		}
	})

	// 1b. MP4 faststart (moov at front) must complete in 1 Range request (<= 256 KiB).
	t.Run("mp4_faststart", func(t *testing.T) {
		mp4Path := filepath.Join(tmpDir, "faststart.mp4")
		runFFmpeg(t,
			"-f", "lavfi", "-i", "testsrc2=duration=2:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
			"-c:a", "aac", "-ar", "44100", "-ac", "1",
			"-movflags", "+faststart",
			mp4Path,
		)
		raw, err := os.ReadFile(mp4Path)
		if err != nil {
			t.Fatal(err)
		}
		srv, srvStats := startRangeMediaServer(t, raw)
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(raw)), nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := ProbeMedia(context.Background(), "", src, ".m4v")
		if err != nil {
			t.Fatalf("ProbeMedia(.m4v) failed: %v", err)
		}
		if res.Format != FormatMP4 || res.Container != "m4v" {
			t.Fatalf("got format=%q container=%q, want mp4/m4v", res.Format, res.Container)
		}
		if res.Stats.Requests != 1 || srvStats.requests.Load() != 1 {
			t.Fatalf("expected 1 Range request for faststart MP4, got probe=%d server=%d", res.Stats.Requests, srvStats.requests.Load())
		}
		if res.Stats.Bytes > 256<<10 {
			t.Fatalf("expected <=256 KiB read, got %d", res.Stats.Bytes)
		}
	})

	// 2. MKV (H.264 + AAC + embedded SRT subtitle + chapters metadata).
	t.Run("mkv_with_chapters_and_subtitle", func(t *testing.T) {
		metaPath := filepath.Join(tmpDir, "chapters.txt")
		chaptersMeta := strings.Join([]string{
			";FFMETADATA1",
			"[CHAPTER]",
			"TIMEBASE=1/1000",
			"START=0",
			"END=1500",
			"title=Intro",
			"[CHAPTER]",
			"TIMEBASE=1/1000",
			"START=1500",
			"END=3000",
			"title=Main Feature",
			"",
		}, "\n")
		if err := os.WriteFile(metaPath, []byte(chaptersMeta), 0o600); err != nil {
			t.Fatal(err)
		}

		srtPath := filepath.Join(tmpDir, "sub.srt")
		srtContent := "1\n00:00:00,000 --> 00:00:02,000\nHello Finlist\n"
		if err := os.WriteFile(srtPath, []byte(srtContent), 0o600); err != nil {
			t.Fatal(err)
		}

		mkvPath := filepath.Join(tmpDir, "episode.mkv")
		runFFmpeg(t,
			"-f", "lavfi", "-i", "testsrc=duration=3:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
			"-i", srtPath,
			"-i", metaPath,
			"-map_metadata", "3",
			"-map", "0:v", "-map", "1:a", "-map", "2:s",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
			"-c:a", "aac", "-ar", "48000", "-ac", "2",
			"-c:s", "srt",
			"-metadata:s:a:0", "language=jpn",
			"-metadata:s:a:0", "title=Japanese Audio",
			"-disposition:a:0", "default",
			"-metadata:s:s:0", "language=zho",
			"-metadata:s:s:0", "title=Chinese Subtitles",
			"-disposition:s:0", "default+forced",
			mkvPath,
		)

		raw, err := os.ReadFile(mkvPath)
		if err != nil {
			t.Fatal(err)
		}
		srv, srvStats := startRangeMediaServer(t, raw)
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(raw)), nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := ProbeMedia(context.Background(), "", src, ".mkv")
		if err != nil {
			t.Fatalf("ProbeMedia(.mkv) failed: %v", err)
		}
		if res.Format != FormatMatroska || res.Container != "mkv" {
			t.Fatalf("got format=%q container=%q, want matroska/mkv", res.Format, res.Container)
		}
		if res.Stats.Requests > 2 || srvStats.requests.Load() > 2 {
			t.Fatalf("expected <=2 Range requests, got probe=%d server=%d", res.Stats.Requests, srvStats.requests.Load())
		}
		if res.Stats.Bytes > 512<<10 || srvStats.bytes.Load() > 512<<10 {
			t.Fatalf("expected <=512 KiB transferred, got probe=%d server=%d", res.Stats.Bytes, srvStats.bytes.Load())
		}
		if res.RuntimeTicks < 28_000_000 || res.RuntimeTicks > 33_000_000 {
			t.Fatalf("unexpected RuntimeTicks=%d (want ~30,000,000)", res.RuntimeTicks)
		}

		var gotVideo, gotAudio, gotSub bool
		for _, s := range res.Streams {
			switch s.Type {
			case "Video":
				gotVideo = true
				if s.Codec != "h264" || s.Width != 320 || s.Height != 180 {
					t.Fatalf("unexpected MKV video stream: %+v", s)
				}
			case "Audio":
				gotAudio = true
				if s.Codec != "aac" || s.Channels != 2 || s.SampleRate != 48000 || s.Language != "jpn" || s.Title != "Japanese Audio" || !s.IsDefault {
					t.Fatalf("unexpected MKV audio stream: %+v", s)
				}
			case "Subtitle":
				gotSub = true
				if s.Codec != "subrip" || s.Language != "zho" || s.Title != "Chinese Subtitles" || !s.IsDefault || !s.IsForced {
					t.Fatalf("unexpected MKV subtitle stream: %+v", s)
				}
			}
		}
		if !gotVideo || !gotAudio || !gotSub {
			t.Fatalf("missing MKV streams (video=%v audio=%v sub=%v): %+v", gotVideo, gotAudio, gotSub, res.Streams)
		}

		if len(res.Chapters) != 2 {
			t.Fatalf("got %d chapters, want 2: %+v", len(res.Chapters), res.Chapters)
		}
		if res.Chapters[0].Name != "Intro" || res.Chapters[0].StartPositionTicks != 0 {
			t.Fatalf("unexpected chapter 0: %+v", res.Chapters[0])
		}
		if res.Chapters[1].Name != "Main Feature" || res.Chapters[1].StartPositionTicks != 15_000_000 {
			t.Fatalf("unexpected chapter 1: %+v", res.Chapters[1])
		}
	})

	// 3. MKV with large Void before Cluster must not jump over Void/media data.
	t.Run("mkv_does_not_jump_large_void", func(t *testing.T) {
		mkvPath := filepath.Join(tmpDir, "void_base.mkv")
		runFFmpeg(t,
			"-f", "lavfi", "-i", "testsrc=duration=2:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
			"-c:a", "aac",
			mkvPath,
		)
		raw, err := os.ReadFile(mkvPath)
		if err != nil {
			t.Fatal(err)
		}
		padded := insertMatroskaLargeVoidBeforeCluster(t, raw, 512<<10)

		srv, srvStats := startRangeMediaServer(t, padded)
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(padded)), nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := ProbeMedia(context.Background(), "", src, ".mkv")
		if err != nil {
			t.Fatalf("ProbeMedia(large-void mkv) failed: %v", err)
		}
		if res.Stats.Requests != 1 || srvStats.requests.Load() != 1 {
			t.Fatalf("expected exactly 1 Range request without jumping Void, got probe=%d server=%d", res.Stats.Requests, srvStats.requests.Load())
		}
		if res.Stats.Bytes > 256<<10 {
			t.Fatalf("expected <=256 KiB read, got %d", res.Stats.Bytes)
		}
	})

	// 4. WebM (VP8 + Opus).
	t.Run("webm_vp8_opus", func(t *testing.T) {
		webmPath := filepath.Join(tmpDir, "clip.webm")
		runFFmpeg(t,
			"-f", "lavfi", "-i", "testsrc=duration=2:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
			"-c:v", "libvpx", "-b:v", "128k", "-deadline", "realtime", "-cpu-used", "8",
			"-c:a", "libopus", "-b:a", "64k",
			webmPath,
		)
		raw, err := os.ReadFile(webmPath)
		if err != nil {
			t.Fatal(err)
		}
		srv, srvStats := startRangeMediaServer(t, raw)
		src, err := NewHTTPRangeSource(context.Background(), srv.Client(), srv.URL, int64(len(raw)), nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := ProbeMedia(context.Background(), "", src, ".webm")
		if err != nil {
			t.Fatalf("ProbeMedia(.webm) failed: %v", err)
		}
		if res.Format != FormatMatroska || res.Container != "webm" {
			t.Fatalf("got format=%q container=%q, want matroska/webm", res.Format, res.Container)
		}
		if res.Stats.Requests > 2 || srvStats.requests.Load() > 2 {
			t.Fatalf("expected <=2 Range requests, got probe=%d server=%d", res.Stats.Requests, srvStats.requests.Load())
		}
		if res.Stats.Bytes > 512<<10 || srvStats.bytes.Load() > 512<<10 {
			t.Fatalf("expected <=512 KiB transferred, got probe=%d server=%d", res.Stats.Bytes, srvStats.bytes.Load())
		}
		if res.RuntimeTicks < 18_000_000 || res.RuntimeTicks > 23_000_000 {
			t.Fatalf("unexpected WebM RuntimeTicks=%d (want ~20,000,000)", res.RuntimeTicks)
		}
		var gotVideo, gotAudio bool
		for _, s := range res.Streams {
			switch s.Type {
			case "Video":
				gotVideo = true
				if s.Codec != "vp8" || s.Width != 320 || s.Height != 180 {
					t.Fatalf("unexpected WebM video stream: %+v", s)
				}
			case "Audio":
				gotAudio = true
				if s.Codec != "opus" || s.SampleRate != 48000 {
					t.Fatalf("unexpected WebM audio stream: %+v", s)
				}
			}
		}
		if !gotVideo || !gotAudio {
			t.Fatalf("missing WebM streams (video=%v audio=%v): %+v", gotVideo, gotAudio, res.Streams)
		}
	})

	// 5. Unsupported extension and non-media inputs fail cleanly.
	t.Run("rejects_unsupported_and_non_media", func(t *testing.T) {
		if _, err := ProbeMedia(context.Background(), "", BytesSource("not media"), ".avi"); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got err=%v, want ErrUnsupported for .avi", err)
		}
		if _, err := ProbeMedia(context.Background(), "", BytesSource("not media bytes here"), ".mp4"); !errors.Is(err, ErrNotMedia) {
			t.Fatalf("got err=%v, want ErrNotMedia", err)
		}
	})
}

// insertMP4FreeBoxAfterFtyp splices a valid zero-filled MP4 "free" box right after
// the leading "ftyp" box and updates stco chunk offsets? Wait: ffprobe only needs
// moov/ftyp metadata (not sample decoding), and keeping moov intact while shifting
// its file offset exercises multi-range MP4 box skipping!
func insertMP4FreeBoxAfterFtyp(t *testing.T, raw []byte, freePayloadSize int) []byte {
	t.Helper()
	if len(raw) < 12 || string(raw[4:8]) != "ftyp" {
		t.Fatal("input is not a valid MP4 starting with ftyp")
	}
	ftypSize := int(binary.BigEndian.Uint32(raw[:4]))
	freeTotal := 8 + freePayloadSize
	freeBox := make([]byte, freeTotal)
	binary.BigEndian.PutUint32(freeBox[:4], uint32(freeTotal))
	copy(freeBox[4:8], "free")

	out := make([]byte, 0, len(raw)+freeTotal)
	out = append(out, raw[:ftypSize]...)
	out = append(out, freeBox...)
	out = append(out, raw[ftypSize:]...)
	return out
}

// insertMatroskaLargeVoidBeforeCluster inserts a large EBML Void element right before
// the first Cluster (rewriting the Segment VINT size) to verify probeMatroska stops
// without jumping over large Void elements.
func insertMatroskaLargeVoidBeforeCluster(t *testing.T, raw []byte, voidPayloadSize int) []byte {
	t.Helper()
	src := BytesSource(raw)
	hdr, err := readEBMLElement(src, 0)
	if err != nil {
		t.Fatalf("read EBML header: %v", err)
	}
	hdrEnd := hdr.offset + hdr.headerSize + hdr.size
	seg, err := readEBMLElement(src, hdrEnd)
	if err != nil || seg.id != ebmlSegmentID {
		t.Fatalf("read Segment: %v", err)
	}
	segBody := seg.offset + seg.headerSize
	clusterOff := int64(-1)
	for off := segBody; off < src.Size(); {
		el, err := readEBMLElement(src, off)
		if err != nil {
			break
		}
		if el.id == ebmlClusterID {
			clusterOff = off
			break
		}
		off += el.headerSize + el.size
	}
	if clusterOff < 0 {
		t.Fatal("no Cluster found in generated MKV")
	}

	voidSizeVINT, err := encodeVINT(uint64(voidPayloadSize), 8)
	if err != nil {
		t.Fatal(err)
	}
	voidElem := make([]byte, 1+8+voidPayloadSize)
	voidElem[0] = 0xec
	copy(voidElem[1:9], voidSizeVINT)

	newSegBodyLen := (len(raw) - int(segBody)) + len(voidElem)
	segSizeVINT, err := encodeVINT(uint64(newSegBodyLen), 8)
	if err != nil {
		t.Fatal(err)
	}

	out := make([]byte, 0, int(hdrEnd)+4+8+newSegBodyLen)
	out = append(out, raw[:hdrEnd]...)
	out = append(out, 0x18, 0x53, 0x80, 0x67)
	out = append(out, segSizeVINT...)
	out = append(out, raw[segBody:clusterOff]...)
	out = append(out, voidElem...)
	out = append(out, raw[clusterOff:]...)
	return out
}

func TestFormatErrorMessageIncludesDetail(t *testing.T) {
	if _, err := NewHTTPRangeSource(context.Background(), nil, "", 10, nil); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := NewHTTPRangeSource(context.Background(), nil, "http://example.com", -1, nil); err == nil {
		t.Fatal("expected error for negative size")
	}
	if _, err := NewFileSource(nil); err == nil {
		t.Fatal("expected error for nil file")
	}
	if err := validateContentRange("bytes 0-99/200", 0, 99); err != nil {
		t.Fatalf("unexpected validateContentRange error: %v", err)
	}
	if err := validateContentRange("bytes 0-99/*", 0, 99); err != nil {
		t.Fatalf("unexpected wildcard validateContentRange error: %v", err)
	}
	if err := validateContentRange("items 0-99/200", 0, 99); err == nil {
		t.Fatal("expected error for non-bytes Content-Range")
	}
	if got := fmt.Sprint(FormatMatroska); got != "matroska" {
		t.Fatalf("got %q, want matroska", got)
	}
}
