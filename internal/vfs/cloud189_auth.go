package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

const (
	defaultCloud189PollInterval = 2 * time.Second
	defaultCloud189AuthTimeout  = 3 * time.Minute
)

var (
	reCloud189Lt      = regexp.MustCompile(`lt\s*=\s*"([^"]+)"`)
	reCloud189ParamID = regexp.MustCompile(`paramId\s*=\s*"([^"]+)"`)
	reCloud189ReqID   = regexp.MustCompile(`reqId\s*=\s*"([^"]+)"`)
)

// Cloud189AuthOptions configures interactive QR code login for Tianyi Cloud Drive (189Cloud).
// No captcha solving or OCR is ever performed.
type Cloud189AuthOptions struct {
	AuthBaseURL  string        // optional override for https://open.e.189.cn
	APIBaseURL   string        // optional override for https://api.cloud.189.cn
	WebBaseURL   string        // optional override for https://cloud.189.cn (defaults to AuthBaseURL when AuthBaseURL is overridden)
	HTTPClient   *http.Client  // optional override
	Out          io.Writer     // defaults to os.Stdout
	PollInterval time.Duration // optional override (default 2s)
	Timeout      time.Duration // optional override (default 3m)
}

type cloud189QRLoginBaseParams struct {
	Lt      string
	ParamID string
	ReqID   string
}

type cloud189QRUUIDResp struct {
	UUID       string `json:"uuid"`
	EncodeUUID string `json:"encodeuuid"`
	EncryUUID  string `json:"encryuuid"`
}

type cloud189QRStateResp struct {
	Status      int    `json:"status"`
	RedirectURL string `json:"redirectUrl"`
	Msg         string `json:"msg"`
}

// Auth189QRCode executes the Tianyi Cloud Drive PC QR code login flow matching OpenList 189pc:
//  1. Fetch login session parameters (lt, paramId, reqId) from unifyLoginForPC.action
//  2. Request QR login UUID from getUUID.do
//  3. Render terminal QR code and print QR image URL and scan link to opts.Out
//  4. Poll qrcodeLoginState.do until confirmed, expired, or canceled
//  5. Exchange redirectUrl at getSessionForPC.action for accessToken + refreshToken
func Auth189QRCode(ctx context.Context, opts Cloud189AuthOptions) (*OAuthResult, error) {
	authBase := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	webBase := strings.TrimRight(strings.TrimSpace(opts.WebBaseURL), "/")

	if webBase == "" {
		if authBase != "" {
			webBase = authBase
		} else {
			webBase = defaultCloud189WebURL
		}
	}
	if authBase == "" {
		authBase = defaultCloud189AuthURL
	}
	if apiBase == "" {
		apiBase = defaultCloud189APIURL
	}

	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultCloud189PollInterval
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultCloud189AuthTimeout
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: create cookie jar: %w", err)
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
	}
	if opts.HTTPClient != nil {
		client.Transport = opts.HTTPClient.Transport
		if opts.HTTPClient.Timeout > 0 {
			client.Timeout = opts.HTTPClient.Timeout
		}
		if opts.HTTPClient.CheckRedirect != nil {
			client.CheckRedirect = opts.HTTPClient.CheckRedirect
		}
	}

	authCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Step 1: Initialize login parameters (lt, paramId, reqId).
	baseParams, err := fetchCloud189QRBaseParams(authCtx, client, webBase)
	if err != nil {
		return nil, err
	}

	// Step 2: Obtain QR login UUID / encryuuid.
	qrInfo, err := fetchCloud189QRUUID(authCtx, client, authBase, baseParams)
	if err != nil {
		return nil, err
	}

	// Step 3: Render terminal QR code and display QR image URL and raw scan payload on Out.
	qrImageURL := buildCloud189QRImageURL(authBase, qrInfo.UUID, qrInfo.EncodeUUID, baseParams.ReqID)

	fmt.Fprintln(out, "Tianyi Cloud Drive (189pc) QR Code Login:")
	if q, err := qrcode.New(qrInfo.UUID, qrcode.Medium); err == nil {
		fmt.Fprint(out, q.ToSmallString(false))
	}
	fmt.Fprintf(out, "  QR Image URL : %s\n", qrImageURL)
	fmt.Fprintf(out, "  QR Scan Link : %s\n", qrInfo.UUID)
	fmt.Fprintln(out, "Scan the QR code above (or open the QR Image URL) with the Tianyi Cloud Drive mobile app and confirm login...")

	// Step 4: Poll qrcodeLoginState.do until confirmed.
	redirectURL, err := pollCloud189QRState(authCtx, client, authBase, baseParams, qrInfo, pollInterval, out)
	if err != nil {
		return nil, err
	}

	// Step 5: Exchange redirectUrl for PC session + accessToken + refreshToken.
	return exchangeCloud189RedirectURL(authCtx, client, apiBase, webBase, redirectURL)
}

func fetchCloud189QRBaseParams(ctx context.Context, client *http.Client, webBase string) (*cloud189QRLoginBaseParams, error) {
	q := url.Values{}
	q.Set("appId", cloud189AppID)
	q.Set("clientType", cloud189ClientType)
	q.Set("returnURL", cloud189ReturnURL)
	q.Set("timeStamp", strconv.FormatInt(time.Now().UTC().UnixMilli(), 10))

	reqURL := webBase + "/api/portal/unifyLoginForPC.action?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: build login init request: %w", err)
	}
	req.Header.Set("User-Agent", defaultCloud189UserAgent)
	req.Header.Set("Referer", webBase)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: fetch login page: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("189pc auth: read login page: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("189pc auth: unifyLoginForPC HTTP %d", resp.StatusCode)
	}

	page := string(body)
	ltMatch := reCloud189Lt.FindStringSubmatch(page)
	paramMatch := reCloud189ParamID.FindStringSubmatch(page)
	reqMatch := reCloud189ReqID.FindStringSubmatch(page)
	if len(ltMatch) < 2 || len(paramMatch) < 2 || len(reqMatch) < 2 {
		return nil, errors.New("189pc auth: failed to extract login parameters (lt/paramId/reqId) from login page")
	}

	return &cloud189QRLoginBaseParams{
		Lt:      ltMatch[1],
		ParamID: paramMatch[1],
		ReqID:   reqMatch[1],
	}, nil
}

func fetchCloud189QRUUID(ctx context.Context, client *http.Client, authBase string, base *cloud189QRLoginBaseParams) (*cloud189QRUUIDResp, error) {
	form := url.Values{}
	form.Set("appId", cloud189AppID)

	reqURL := authBase + "/api/logbox/oauth2/getUUID.do"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("189pc auth: build getUUID request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", authBase)
	req.Header.Set("Reqid", base.ReqID)
	req.Header.Set("lt", base.Lt)
	req.Header.Set("User-Agent", defaultCloud189UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: request getUUID: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("189pc auth: read getUUID response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("189pc auth: getUUID HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if apiErr := parseCloud189Error(body); apiErr != nil {
		return nil, fmt.Errorf("189pc auth: getUUID error: %s", apiErr.Error())
	}

	var qr cloud189QRUUIDResp
	if err := json.Unmarshal(body, &qr); err != nil {
		return nil, fmt.Errorf("189pc auth: decode getUUID response: %w", err)
	}
	if strings.TrimSpace(qr.UUID) == "" {
		return nil, errors.New("189pc auth: getUUID returned empty uuid")
	}
	return &qr, nil
}

func pollCloud189QRState(
	ctx context.Context,
	client *http.Client,
	authBase string,
	base *cloud189QRLoginBaseParams,
	qr *cloud189QRUUIDResp,
	pollInterval time.Duration,
	out io.Writer,
) (string, error) {
	notifiedScanned := false
	reqURL := authBase + "/api/logbox/oauth2/qrcodeLoginState.do"

	for {
		now := time.Now()
		form := url.Values{}
		form.Set("appId", cloud189AppID)
		form.Set("clientType", cloud189ClientType)
		form.Set("returnUrl", cloud189ReturnURL)
		form.Set("paramId", base.ParamID)
		form.Set("uuid", qr.UUID)
		form.Set("encryuuid", qr.EncryUUID)
		form.Set("date", formatCloud189QRDate(now))
		form.Set("timeStamp", strconv.FormatInt(now.UTC().UnixMilli(), 10))

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
		if err != nil {
			return "", fmt.Errorf("189pc auth: build qrcodeLoginState request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json;charset=UTF-8")
		req.Header.Set("Referer", authBase)
		req.Header.Set("Reqid", base.ReqID)
		req.Header.Set("lt", base.Lt)
		req.Header.Set("User-Agent", defaultCloud189UserAgent)

		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("189pc auth: poll qrcodeLoginState: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("189pc auth: read qrcodeLoginState response: %w", readErr)
		}
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("189pc auth: qrcodeLoginState HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var state cloud189QRStateResp
		if err := json.Unmarshal(body, &state); err != nil {
			return "", fmt.Errorf("189pc auth: decode qrcodeLoginState response: %w", err)
		}

		switch state.Status {
		case 0:
			if strings.TrimSpace(state.RedirectURL) == "" {
				return "", errors.New("189pc auth: login succeeded but redirectUrl is empty")
			}
			return state.RedirectURL, nil
		case -106:
			// Waiting to be scanned.
		case -11002:
			if !notifiedScanned {
				fmt.Fprintln(out, "QR code scanned! Please confirm login on your phone...")
				notifiedScanned = true
			}
		case -11001:
			return "", errors.New("189pc auth: QR code expired, please try again")
		default:
			return "", fmt.Errorf("189pc auth: QR code login failed (status %d): %s", state.Status, state.Msg)
		}

		if err := sleepWithContext(ctx, pollInterval); err != nil {
			return "", fmt.Errorf("189pc auth: %w", err)
		}
	}
}

func exchangeCloud189RedirectURL(ctx context.Context, client *http.Client, apiBase, webBase, redirectURL string) (*OAuthResult, error) {
	q := cloud189ClientSuffix()
	q.Set("redirectURL", redirectURL)

	reqURL := apiBase + "/getSessionForPC.action?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: build getSessionForPC request: %w", err)
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", webBase)
	req.Header.Set("X-Request-ID", cloud189NewUUID())
	req.Header.Set("User-Agent", defaultCloud189UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("189pc auth: exchange redirectURL: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("189pc auth: read getSessionForPC response: %w", readErr)
	}
	if apiErr := parseCloud189Error(body); apiErr != nil {
		return nil, fmt.Errorf("189pc auth: getSessionForPC error: %s", apiErr.Error())
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("189pc auth: getSessionForPC HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenInfo cloud189AppSessionResp
	if err := json.Unmarshal(body, &tokenInfo); err != nil {
		return nil, fmt.Errorf("189pc auth: decode getSessionForPC response: %w", err)
	}
	if tokenInfo.ResCode != 0 {
		return nil, fmt.Errorf("189pc auth: getSessionForPC failed (res_code=%d): %s", tokenInfo.ResCode, tokenInfo.ResMessage)
	}

	accessToken := strings.TrimSpace(tokenInfo.AccessToken)
	refreshToken := strings.TrimSpace(tokenInfo.RefreshToken)
	if accessToken == "" && refreshToken == "" {
		return nil, errors.New("189pc auth: getSessionForPC returned neither accessToken nor refreshToken")
	}

	var expiresAt time.Time
	if tokenInfo.ExpiresIn > 0 {
		expiresAt = time.Now().UTC().Add(time.Duration(tokenInfo.ExpiresIn) * time.Second)
	}

	return &OAuthResult{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "189pc",
		ExpiresAt:    expiresAt,
	}, nil
}

// formatCloud189QRDate matches OpenList 189pc formatDate ("YYYY-MM-DDHH:mm:ss.SSS").
func formatCloud189QRDate(t time.Time) string {
	return t.Format("2006-01-0215:04:05.000")
}

// buildCloud189QRImageURL builds the QR image URL using a single URL-encoding of uuid.
// getUUID.do returns encodeuuid already URL-encoded, so it is used raw only as a fallback when uuid is empty.
func buildCloud189QRImageURL(authBase, uuid, encodeUUID, reqID string) string {
	encodedUUID := url.QueryEscape(uuid)
	if uuid == "" {
		encodedUUID = encodeUUID
	}
	return fmt.Sprintf("%s/api/logbox/oauth2/image.do?uuid=%s&REQID=%s",
		authBase, encodedUUID, url.QueryEscape(reqID))
}
