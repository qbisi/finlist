package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/qbisi/finlist/internal/db"
)

const ticksPerSecond = 1e7

// ProbeResult contains normalized container, stream, and chapter metadata
// extracted via sparse probing and ffprobe.
type ProbeResult struct {
	Format       Format
	Container    string
	RuntimeTicks int64
	Bitrate      int
	Streams      []db.MediaStreamInfo
	Chapters     []db.ChapterInfo
	Stats        Stats
}

// ProbeMedia builds a minimal sparse container plan from source, materializes it
// into a temporary sparse file, and extracts normalized media metadata with ffprobe.
func ProbeMedia(ctx context.Context, ffprobePath string, source Source, ext string) (*ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("nil media source")
	}

	cleanExt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	if cleanExt != "" {
		switch cleanExt {
		case "mkv", "webm", "mp4", "m4v":
		default:
			return nil, fmt.Errorf("%w: unsupported extension %q", ErrUnsupported, ext)
		}
	}

	planRes, err := Probe(source, DefaultBudget)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	container := cleanExt
	if container == "" {
		switch planRes.Format {
		case FormatMP4:
			container = "mp4"
		default:
			container = "mkv"
		}
	}

	tmpPath, cleanup, err := materializeSparsePlan(planRes.Plan, "."+container)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if strings.TrimSpace(ffprobePath) == "" {
		ffprobePath = "ffprobe"
	}
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		tmpPath,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("ffprobe failed: %w: %s", err, errMsg)
		}
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}

	res, err := parseFFprobeJSON(stdout.Bytes(), planRes.Plan.Size())
	if err != nil {
		return nil, err
	}
	res.Format = planRes.Format
	res.Container = container
	res.Stats = planRes.Stats
	return res, nil
}

func materializeSparsePlan(plan *Plan, suffix string) (string, func(), error) {
	tmpFile, err := os.CreateTemp("", "finlist-probe-*"+suffix)
	if err != nil {
		return "", nil, fmt.Errorf("create temp sparse file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if err := tmpFile.Truncate(plan.Size()); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return "", nil, fmt.Errorf("truncate temp sparse file: %w", err)
	}
	for _, extent := range plan.Extents() {
		if len(extent.Data) == 0 {
			continue
		}
		if _, err := tmpFile.WriteAt(extent.Data, extent.Offset); err != nil {
			_ = tmpFile.Close()
			cleanup()
			return "", nil, fmt.Errorf("write sparse extent at %d: %w", extent.Offset, err)
		}
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp sparse file: %w", err)
	}
	return tmpPath, cleanup, nil
}

type ffprobeOutput struct {
	Format   ffprobeFormat    `json:"format"`
	Streams  []ffprobeStream  `json:"streams"`
	Chapters []ffprobeChapter `json:"chapters"`
}

type ffprobeFormat struct {
	FormatName string            `json:"format_name"`
	Duration   string            `json:"duration"`
	Size       string            `json:"size"`
	BitRate    string            `json:"bit_rate"`
	Tags       map[string]string `json:"tags"`
}

type ffprobeDisposition struct {
	Default     int `json:"default"`
	Forced      int `json:"forced"`
	AttachedPic int `json:"attached_pic"`
}

type ffprobeSideData struct {
	SideDataType string `json:"side_data_type"`
}

type ffprobeStream struct {
	Index              int                `json:"index"`
	CodecName          string             `json:"codec_name"`
	CodecType          string             `json:"codec_type"`
	Profile            string             `json:"profile"`
	Width              int                `json:"width"`
	Height             int                `json:"height"`
	DisplayAspectRatio string             `json:"display_aspect_ratio"`
	PixFmt             string             `json:"pix_fmt"`
	ColorTransfer      string             `json:"color_transfer"`
	ColorPrimaries     string             `json:"color_primaries"`
	ColorSpace         string             `json:"color_space"`
	RFrameRate         string             `json:"r_frame_rate"`
	AvgFrameRate       string             `json:"avg_frame_rate"`
	BitRate            string             `json:"bit_rate"`
	BitsPerRawSample   string             `json:"bits_per_raw_sample"`
	SampleRate         string             `json:"sample_rate"`
	Channels           int                `json:"channels"`
	ChannelLayout      string             `json:"channel_layout"`
	Duration           string             `json:"duration"`
	Disposition        ffprobeDisposition `json:"disposition"`
	Tags               map[string]string  `json:"tags"`
	SideDataList       []ffprobeSideData  `json:"side_data_list"`
}

type ffprobeChapter struct {
	ID        int64             `json:"id"`
	TimeBase  string            `json:"time_base"`
	Start     int64             `json:"start"`
	StartTime string            `json:"start_time"`
	End       int64             `json:"end"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

func parseFFprobeJSON(data []byte, fileSize int64) (*ProbeResult, error) {
	var raw ffprobeOutput
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode ffprobe JSON: %w", err)
	}

	durationSec := parseFloat(raw.Format.Duration)
	if durationSec <= 0 {
		for _, s := range raw.Streams {
			if d := parseFloat(s.Duration); d > durationSec {
				durationSec = d
			}
			if d := parseDurationTag(getTag(s.Tags, "DURATION")); d > durationSec {
				durationSec = d
			}
		}
	}

	var runtimeTicks int64
	if durationSec > 0 {
		runtimeTicks = int64(math.Round(durationSec * ticksPerSecond))
	}

	bitrate := parseInt(raw.Format.BitRate)
	if bitrate <= 0 && fileSize > 0 && durationSec > 0 {
		bitrate = int(math.Round(float64(fileSize*8) / durationSec))
	}

	streams := make([]db.MediaStreamInfo, 0, len(raw.Streams))
	for _, s := range raw.Streams {
		info, ok := mapFFprobeStream(s)
		if !ok {
			continue
		}
		streams = append(streams, info)
	}

	chapters := make([]db.ChapterInfo, 0, len(raw.Chapters))
	for i, ch := range raw.Chapters {
		startSec := parseFloat(ch.StartTime)
		if ch.StartTime == "" && ch.Start > 0 {
			if tb := parseRational(ch.TimeBase); tb > 0 {
				startSec = float64(ch.Start) * tb
			}
		}
		if startSec < 0 {
			startSec = 0
		}
		name := strings.TrimSpace(getTag(ch.Tags, "title"))
		if name == "" {
			name = fmt.Sprintf("Chapter %d", i+1)
		}
		chapters = append(chapters, db.ChapterInfo{
			StartPositionTicks: int64(math.Round(startSec * ticksPerSecond)),
			Name:               name,
		})
	}

	return &ProbeResult{
		RuntimeTicks: runtimeTicks,
		Bitrate:      bitrate,
		Streams:      streams,
		Chapters:     chapters,
	}, nil
}

func mapFFprobeStream(s ffprobeStream) (db.MediaStreamInfo, bool) {
	var streamType string
	switch strings.ToLower(s.CodecType) {
	case "video":
		if s.Disposition.AttachedPic != 0 {
			return db.MediaStreamInfo{}, false
		}
		streamType = "Video"
	case "audio":
		streamType = "Audio"
	case "subtitle":
		streamType = "Subtitle"
	default:
		return db.MediaStreamInfo{}, false
	}

	profile := strings.TrimSpace(s.Profile)
	if strings.EqualFold(profile, "unknown") {
		profile = ""
	}

	info := db.MediaStreamInfo{
		Type:      streamType,
		Index:     s.Index,
		Codec:     strings.ToLower(strings.TrimSpace(s.CodecName)),
		Profile:   profile,
		Language:  strings.TrimSpace(getTag(s.Tags, "language")),
		Title:     strings.TrimSpace(getTag(s.Tags, "title")),
		IsDefault: s.Disposition.Default != 0,
		IsForced:  s.Disposition.Forced != 0,
	}

	switch streamType {
	case "Video":
		info.Width = s.Width
		info.Height = s.Height
		info.BitRate = streamBitRate(s)
		info.BitDepth = detectBitDepth(s.BitsPerRawSample, s.PixFmt, info.Profile)
		info.AverageFPS = parseRational(s.AvgFrameRate)
		info.RealFPS = parseRational(s.RFrameRate)
		info.AspectRatio = detectAspectRatio(s.DisplayAspectRatio, s.Width, s.Height)
		info.VideoRange, info.VideoRangeType = detectVideoRange(s)
		info.DisplayTitle = buildVideoDisplayTitle(info)
	case "Audio":
		info.Channels = s.Channels
		info.SampleRate = parseInt(s.SampleRate)
		info.BitRate = streamBitRate(s)
		info.DisplayTitle = buildAudioDisplayTitle(info, s.ChannelLayout)
	case "Subtitle":
		info.DisplayTitle = buildSubtitleDisplayTitle(info)
	}

	return info, true
}

func streamBitRate(s ffprobeStream) int {
	if br := parseInt(s.BitRate); br > 0 {
		return br
	}
	if br := parseInt(getTag(s.Tags, "BPS")); br > 0 {
		return br
	}
	for k, v := range s.Tags {
		if strings.HasPrefix(strings.ToUpper(k), "BPS-") {
			if br := parseInt(v); br > 0 {
				return br
			}
		}
	}
	return 0
}

func detectBitDepth(bitsPerRawSample, pixFmt, profile string) int {
	if bits := parseInt(bitsPerRawSample); bits > 0 {
		return bits
	}
	pf := strings.ToLower(strings.TrimSpace(pixFmt))
	if pf != "" {
		switch {
		case strings.Contains(pf, "16le") || strings.Contains(pf, "16be") || strings.Contains(pf, "p16"):
			return 16
		case strings.Contains(pf, "12le") || strings.Contains(pf, "12be") || strings.Contains(pf, "p12"):
			return 12
		case strings.Contains(pf, "10le") || strings.Contains(pf, "10be") || strings.Contains(pf, "p010") || strings.Contains(pf, "p10"):
			return 10
		default:
			return 8
		}
	}
	prof := strings.ToLower(profile)
	switch {
	case strings.Contains(prof, "12"):
		return 12
	case strings.Contains(prof, "10"):
		return 10
	default:
		return 0
	}
}

func detectAspectRatio(dar string, width, height int) string {
	dar = strings.TrimSpace(dar)
	if dar != "" && dar != "0:1" && !strings.EqualFold(dar, "N/A") {
		return dar
	}
	if width > 0 && height > 0 {
		g := gcd(width, height)
		return fmt.Sprintf("%d:%d", width/g, height/g)
	}
	return ""
}

func detectVideoRange(s ffprobeStream) (string, string) {
	var hasDOVI, hasHDR10Plus bool
	for _, sd := range s.SideDataList {
		typ := strings.ToLower(sd.SideDataType)
		if strings.Contains(typ, "dovi") || strings.Contains(typ, "dolby vision") {
			hasDOVI = true
		}
		if strings.Contains(typ, "smpte2094-40") || strings.Contains(typ, "hdr10+") {
			hasHDR10Plus = true
		}
	}

	transfer := strings.ToLower(strings.TrimSpace(s.ColorTransfer))
	switch transfer {
	case "smpte2084":
		switch {
		case hasDOVI:
			return "HDR", "DOVIWithHDR10"
		case hasHDR10Plus:
			return "HDR", "HDR10Plus"
		default:
			return "HDR", "HDR10"
		}
	case "arib-std-b67":
		if hasDOVI {
			return "HDR", "DOVIWithHLG"
		}
		return "HDR", "HLG"
	default:
		if hasDOVI {
			return "HDR", "DOVI"
		}
		return "SDR", "SDR"
	}
}

func buildVideoDisplayTitle(info db.MediaStreamInfo) string {
	var parts []string
	switch {
	case info.Width >= 3800 || info.Height >= 2100:
		parts = append(parts, "4K")
	case info.Height >= 1000:
		parts = append(parts, "1080p")
	case info.Height >= 700:
		parts = append(parts, "720p")
	case info.Height > 0:
		parts = append(parts, fmt.Sprintf("%dp", info.Height))
	}
	if info.Codec != "" {
		parts = append(parts, strings.ToUpper(info.Codec))
	}
	if info.VideoRangeType != "" {
		parts = append(parts, info.VideoRangeType)
	}
	return strings.Join(parts, " ")
}

func buildAudioDisplayTitle(info db.MediaStreamInfo, channelLayout string) string {
	if info.Title != "" {
		return info.Title
	}
	var parts []string
	if info.Language != "" {
		parts = append(parts, strings.ToUpper(info.Language))
	}
	if info.Codec != "" {
		parts = append(parts, strings.ToUpper(info.Codec))
	}
	if channelLayout != "" {
		parts = append(parts, channelLayout)
	} else if info.Channels > 0 {
		parts = append(parts, fmt.Sprintf("%dch", info.Channels))
	}
	return strings.Join(parts, " - ")
}

func buildSubtitleDisplayTitle(info db.MediaStreamInfo) string {
	if info.Title != "" {
		return info.Title
	}
	var parts []string
	if info.Language != "" {
		parts = append(parts, strings.ToUpper(info.Language))
	}
	if info.Codec != "" {
		parts = append(parts, strings.ToUpper(info.Codec))
	}
	if info.IsForced {
		parts = append(parts, "Forced")
	}
	if info.IsDefault {
		parts = append(parts, "Default")
	}
	return strings.Join(parts, " - ")
}

func getTag(tags map[string]string, key string) string {
	if len(tags) == 0 {
		return ""
	}
	if v, ok := tags[key]; ok {
		return v
	}
	for k, v := range tags {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func parseInt(s string) int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return v
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func parseRational(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	numStr, denStr, hasSlash := strings.Cut(s, "/")
	if !hasSlash {
		return parseFloat(s)
	}
	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0
	}
	den, err := strconv.ParseFloat(denStr, 64)
	if err != nil || den == 0 {
		return 0
	}
	v := num / den
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func parseDurationTag(s string) float64 {
	// Parses Matroska DURATION tag format "HH:MM:SS.nnnnnnnnn".
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 3 {
		return 0
	}
	hours := parseFloat(parts[0])
	minutes := parseFloat(parts[1])
	seconds := parseFloat(parts[2])
	return hours*3600 + minutes*60 + seconds
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return 1
	}
	return a
}
