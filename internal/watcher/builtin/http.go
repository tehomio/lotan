package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// HTTPPlugin implements HTTP/JSON health probes (including expect_status,
// expect_empty_array, and arr_stalled_import) and allowlisted *arr Tier 1
// remediations (arr_command and arr_manual_import).
type HTTPPlugin struct {
	client *http.Client
}

var (
	_ watcher.ProbePlugin       = (*HTTPPlugin)(nil)
	_ watcher.RemediationPlugin = (*HTTPPlugin)(nil)
)

// NewHTTPPlugin constructs an HTTPPlugin using client (or a default HTTP
// client if nil).
func NewHTTPPlugin(client *http.Client) *HTTPPlugin {
	if client == nil {
		client = defaultHTTPClient()
	}
	return &HTTPPlugin{client: client}
}

// Name implements watcher.Plugin.
func (p *HTTPPlugin) Name() string { return "http" }

// Probe implements watcher.ProbePlugin.
func (p *HTTPPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	targetURL := paramString(req.Params, "url")
	if targetURL == "" {
		targetURL = strings.TrimSpace(req.Endpoint)
	}
	if targetURL == "" {
		return watcher.ProbeResult{}, errors.New("http probe: url is required")
	}
	method := paramString(req.Params, "method")
	if method == "" {
		method = http.MethodGet
	}
	expectStatus, err := paramInt(req.Params, "expect_status", http.StatusOK)
	if err != nil {
		return watcher.ProbeResult{}, fmt.Errorf("http probe: %w", err)
	}
	expectEmptyArray := paramBool(req.Params, "expect_empty_array", false)
	checkKind := paramString(req.Params, "check_kind")

	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.Params, "secret_ref"))
	if err != nil {
		return watcher.ProbeResult{}, fmt.Errorf("http probe: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return watcher.ProbeResult{}, fmt.Errorf("http probe: build request: %s", watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Accept", "application/json")
	applyAuthHeader(httpReq, paramString(req.Params, "auth_header"), paramString(req.Params, "auth_scheme"), secret)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		ev, trunc := watcher.ScrubEvidence(map[string]any{"url": targetURL, "error": err.Error()}, secrets...)
		return watcher.ProbeResult{
			Status:       watcher.StatusFailing,
			Summary:      watcher.ScrubSummary(fmt.Sprintf("HTTP request failed: %v", err), secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc,
			Duration:     time.Since(start),
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()

	body, bodyTrunc, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return watcher.ProbeResult{}, fmt.Errorf("http probe: read body: %s", watcher.ScrubError(err, secrets...))
	}

	if resp.StatusCode != expectStatus {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"url":           targetURL,
			"status_code":   resp.StatusCode,
			"expect_status": expectStatus,
			"body":          string(body),
		}, secrets...)
		return watcher.ProbeResult{
			Status:          watcher.StatusFailing,
			Summary:         watcher.ScrubSummary(fmt.Sprintf("unexpected HTTP status %d (expected %d)", resp.StatusCode, expectStatus), secrets...),
			FingerprintHint: fmt.Sprintf("http-status-%d", resp.StatusCode),
			EvidenceJSON:    ev,
			Truncated:       trunc || bodyTrunc,
			Duration:        time.Since(start),
		}, nil
	}

	if checkKind == "arr_stalled_import" {
		return evalArrStalledImport(targetURL, body, bodyTrunc, time.Since(start), secrets)
	}

	if expectEmptyArray {
		var items []any
		if err := json.Unmarshal(body, &items); err != nil {
			ev, trunc := watcher.ScrubEvidence(map[string]any{
				"url":  targetURL,
				"body": string(body),
			}, secrets...)
			return watcher.ProbeResult{
				Status:       watcher.StatusFailing,
				Summary:      watcher.ScrubSummary("expected JSON array response, got invalid JSON", secrets...),
				EvidenceJSON: ev,
				Truncated:    trunc || bodyTrunc,
				Duration:     time.Since(start),
			}, nil
		}
		if len(items) > 0 {
			ev, trunc := watcher.ScrubEvidence(map[string]any{
				"url":   targetURL,
				"count": len(items),
				"items": items,
			}, secrets...)
			return watcher.ProbeResult{
				Status:          watcher.StatusFailing,
				Summary:         watcher.ScrubSummary(fmt.Sprintf("health array non-empty (%d issue(s))", len(items)), secrets...),
				FingerprintHint: fmt.Sprintf("non-empty-array-%d", len(items)),
				EvidenceJSON:    ev,
				Truncated:       trunc || bodyTrunc,
				Duration:        time.Since(start),
			}, nil
		}
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"url":         targetURL,
		"status_code": resp.StatusCode,
	}, secrets...)
	return watcher.ProbeResult{
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("HTTP %d OK", resp.StatusCode), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc || bodyTrunc,
		Duration:     time.Since(start),
	}, nil
}

type arrQueueResponse struct {
	TotalRecords int              `json:"totalRecords"`
	Records      []arrQueueRecord `json:"records"`
}

type arrQueueRecord struct {
	ID                    int64  `json:"id"`
	Title                 string `json:"title"`
	DownloadID            string `json:"downloadId"`
	Status                string `json:"status"`
	TrackedDownloadStatus string `json:"trackedDownloadStatus"`
	TrackedDownloadState  string `json:"trackedDownloadState"`
	ErrorMessage          string `json:"errorMessage,omitempty"`
	StatusMessages        []any  `json:"statusMessages,omitempty"`
}

func evalArrStalledImport(targetURL string, body []byte, bodyTrunc bool, dur time.Duration, secrets []string) (watcher.ProbeResult, error) {
	var records []arrQueueRecord
	var wrapped arrQueueResponse
	if err := json.Unmarshal(body, &wrapped); err == nil && wrapped.Records != nil {
		records = wrapped.Records
	} else if err := json.Unmarshal(body, &records); err != nil {
		ev, trunc := watcher.ScrubEvidence(map[string]any{"url": targetURL, "body": string(body)}, secrets...)
		return watcher.ProbeResult{
			Status:       watcher.StatusFailing,
			Summary:      watcher.ScrubSummary("failed to parse *arr queue JSON", secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc || bodyTrunc,
			Duration:     dur,
		}, nil
	}

	var stalled []map[string]any
	var firstDownloadID string
	for _, rec := range records {
		if isStalledQueueRecord(rec) {
			if firstDownloadID == "" && rec.DownloadID != "" {
				firstDownloadID = rec.DownloadID
			}
			stalled = append(stalled, map[string]any{
				"id":                      rec.ID,
				"title":                   rec.Title,
				"download_id":             rec.DownloadID,
				"tracked_download_status": rec.TrackedDownloadStatus,
				"tracked_download_state":  rec.TrackedDownloadState,
				"error_message":           rec.ErrorMessage,
			})
		}
	}

	if len(stalled) > 0 {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"url":           targetURL,
			"stalled_count": len(stalled),
			"stalled":       stalled,
		}, secrets...)
		hint := "arr-stalled-import"
		if firstDownloadID != "" {
			hint = "arr-stalled-import-" + firstDownloadID
		}
		return watcher.ProbeResult{
			Status:          watcher.StatusFailing,
			Summary:         watcher.ScrubSummary(fmt.Sprintf("%d stalled *arr import(s) in queue", len(stalled)), secrets...),
			FingerprintHint: hint,
			EvidenceJSON:    ev,
			Truncated:       trunc || bodyTrunc,
			Duration:        dur,
		}, nil
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"url":         targetURL,
		"queue_count": len(records),
	}, secrets...)
	return watcher.ProbeResult{
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("*arr queue healthy (%d item(s), 0 stalled)", len(records)), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc || bodyTrunc,
		Duration:     dur,
	}, nil
}

func isStalledQueueRecord(rec arrQueueRecord) bool {
	status := strings.ToLower(strings.TrimSpace(rec.TrackedDownloadStatus))
	state := strings.ToLower(strings.TrimSpace(rec.TrackedDownloadState))
	if status == "warning" || status == "error" {
		return true
	}
	switch state {
	case "importpending", "importblocked", "failedpending":
		return true
	}
	return false
}

// PreCheck implements watcher.RemediationPlugin.
func (p *HTTPPlugin) PreCheck(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	switch req.Action {
	case "arr_command":
		return p.arrCommandPreCheck(ctx, req, validated)
	case "arr_manual_import":
		return p.arrManualImportPreCheck(ctx, req, validated)
	default:
		return watcher.RemediationStepResult{}, fmt.Errorf("http remediation: unsupported action %q", req.Action)
	}
}

// Execute implements watcher.RemediationPlugin.
func (p *HTTPPlugin) Execute(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	switch req.Action {
	case "arr_command":
		return p.arrCommandExecute(ctx, req, validated)
	case "arr_manual_import":
		return p.arrManualImportExecute(ctx, req, validated)
	default:
		return watcher.RemediationStepResult{}, fmt.Errorf("http remediation: unsupported action %q", req.Action)
	}
}

// PostVerify implements watcher.RemediationPlugin.
func (p *HTTPPlugin) PostVerify(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	switch req.Action {
	case "arr_command":
		return p.arrCommandPostVerify(ctx, req)
	case "arr_manual_import":
		return p.arrManualImportPostVerify(ctx, req, validated)
	default:
		return watcher.RemediationStepResult{}, fmt.Errorf("http remediation: unsupported action %q", req.Action)
	}
}

func (p *HTTPPlugin) arrCommandPreCheck(ctx context.Context, req watcher.RemediationRequest, _ map[string]any) (watcher.RemediationStepResult, error) {
	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	cmdName := paramString(req.FixedParams, "command_name")
	if baseURL == "" || apiVer == "" || cmdName == "" {
		return watcher.RemediationStepResult{}, errors.New("arr_command: base_url, api_version, and command_name are required in fixed_params")
	}
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_command precheck: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	checkPath := paramString(req.FixedParams, "post_verify_path")
	if checkPath == "" {
		checkPath = "/api/" + apiVer + "/system/status"
	}
	status, body, err := p.doArrJSON(ctx, http.MethodGet, baseURL+checkPath, nil, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	passed := status >= 200 && status < 300
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"action":      "arr_command",
		"command":     cmdName,
		"status_code": status,
		"body":        string(body),
	}, secrets...)
	st := watcher.StatusOK
	if !passed {
		st = watcher.StatusFailing
	}
	return watcher.RemediationStepResult{
		Passed:       passed,
		Status:       st,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_command precheck HTTP %d for %s", status, cmdName), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func (p *HTTPPlugin) arrCommandExecute(ctx context.Context, req watcher.RemediationRequest, validated map[string]any) (watcher.RemediationStepResult, error) {
	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	cmdName := paramString(req.FixedParams, "command_name")
	if baseURL == "" || apiVer == "" || cmdName == "" {
		return watcher.RemediationStepResult{}, errors.New("arr_command: base_url, api_version, and command_name are required in fixed_params")
	}
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_command execute: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	payload := make(map[string]any, len(validated)+2)
	for k, v := range validated {
		payload[k] = v
	}
	payload["name"] = cmdName
	if _, hasForce := req.FixedParams["force_sync"]; hasForce {
		payload["forceSync"] = paramBool(req.FixedParams, "force_sync", false)
	}

	endpoint := fmt.Sprintf("%s/api/%s/command", baseURL, apiVer)
	status, body, err := p.doArrJSON(ctx, http.MethodPost, endpoint, payload, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	passed := status >= 200 && status < 300
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"action":      "arr_command",
		"command":     cmdName,
		"status_code": status,
		"response":    string(body),
	}, secrets...)
	st := watcher.StatusOK
	if !passed {
		st = watcher.StatusFailing
	}
	return watcher.RemediationStepResult{
		Passed:       passed,
		Status:       st,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_command %s returned HTTP %d", cmdName, status), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func (p *HTTPPlugin) arrCommandPostVerify(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	if baseURL == "" || apiVer == "" {
		return watcher.RemediationStepResult{}, errors.New("arr_command: base_url and api_version are required in fixed_params")
	}
	if delayStr := paramString(req.FixedParams, "post_verify_delay"); delayStr != "" {
		d, err := time.ParseDuration(delayStr)
		if err != nil {
			return watcher.RemediationStepResult{}, fmt.Errorf("arr_command: invalid post_verify_delay: %w", err)
		}
		if err := sleepContext(ctx, d); err != nil {
			return watcher.RemediationStepResult{}, err
		}
	}
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_command postverify: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	verifyPath := paramString(req.FixedParams, "post_verify_path")
	if verifyPath == "" {
		verifyPath = "/api/" + apiVer + "/health"
	}
	status, body, err := p.doArrJSON(ctx, http.MethodGet, baseURL+verifyPath, nil, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	passed := status == http.StatusOK
	var items []any
	if passed {
		if err := json.Unmarshal(body, &items); err == nil && len(items) > 0 {
			passed = false
		}
	}
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"action":      "arr_command",
		"verify_path": verifyPath,
		"status_code": status,
		"issues":      len(items),
	}, secrets...)
	st := watcher.StatusOK
	if !passed {
		st = watcher.StatusFailing
	}
	return watcher.RemediationStepResult{
		Passed:       passed,
		Status:       st,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_command post-verify HTTP %d (%d health issue(s))", status, len(items)), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

type arrManualImportItem struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	FolderName   string `json:"folderName,omitempty"`
	DownloadID   string `json:"downloadId,omitempty"`
	SeriesID     int64  `json:"seriesId,omitempty"`
	MovieID      int64  `json:"movieId,omitempty"`
	EpisodeIDs   []int  `json:"episodeIds,omitempty"`
	Quality      any    `json:"quality,omitempty"`
	Languages    any    `json:"languages,omitempty"`
	ReleaseGroup string `json:"releaseGroup,omitempty"`
	Rejections   []any  `json:"rejections"`
}

func (p *HTTPPlugin) fetchManualImportCandidates(ctx context.Context, req watcher.RemediationRequest, downloadID, secret string, secrets []string) ([]arrManualImportItem, int, error) {
	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	if apiVer == "" {
		apiVer = "v3"
	}
	if baseURL == "" {
		return nil, 0, errors.New("arr_manual_import: base_url is required in fixed_params")
	}
	endpoint := fmt.Sprintf("%s/api/%s/manualimport?downloadId=%s&filterExistingFiles=true", baseURL, apiVer, url.QueryEscape(downloadID))
	status, body, err := p.doArrJSON(ctx, http.MethodGet, endpoint, nil, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return nil, status, err
	}
	if status != http.StatusOK {
		return nil, status, fmt.Errorf("arr_manual_import: manualimport returned HTTP %d", status)
	}
	var items []arrManualImportItem
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, status, fmt.Errorf("arr_manual_import: decode manualimport response: %w", err)
	}
	return items, status, nil
}

func (p *HTTPPlugin) arrManualImportPreCheck(ctx context.Context, req watcher.RemediationRequest, validated map[string]any) (watcher.RemediationStepResult, error) {
	downloadID := paramString(validated, "download_id")
	if downloadID == "" {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: "arr_manual_import: download_id is required",
		}, errors.New("arr_manual_import: download_id is required")
	}
	requireZeroRejections := paramBool(req.FixedParams, "require_zero_rejections", true)
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_manual_import precheck: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	items, status, err := p.fetchManualImportCandidates(ctx, req, downloadID, secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	if len(items) == 0 {
		ev, trunc := watcher.ScrubEvidence(map[string]any{"download_id": downloadID, "candidates": 0}, secrets...)
		return watcher.RemediationStepResult{
			Passed:       false,
			Status:       watcher.StatusFailing,
			Summary:      watcher.ScrubSummary("arr_manual_import precheck failed: no importable files found", secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc,
		}, nil
	}

	rejectionCount := 0
	for _, item := range items {
		rejectionCount += len(item.Rejections)
	}
	if requireZeroRejections && rejectionCount > 0 {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"download_id":     downloadID,
			"candidates":      len(items),
			"rejection_count": rejectionCount,
		}, secrets...)
		return watcher.RemediationStepResult{
			Passed:       false,
			Status:       watcher.StatusFailing,
			Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_manual_import precheck failed: %d rejection(s) present", rejectionCount), secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc,
		}, nil
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"download_id": downloadID,
		"candidates":  len(items),
		"status_code": status,
	}, secrets...)
	return watcher.RemediationStepResult{
		Passed:       true,
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_manual_import precheck passed: %d clean file(s), 0 rejections", len(items)), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func (p *HTTPPlugin) arrManualImportExecute(ctx context.Context, req watcher.RemediationRequest, validated map[string]any) (watcher.RemediationStepResult, error) {
	downloadID := paramString(validated, "download_id")
	if downloadID == "" {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: "arr_manual_import: download_id is required",
		}, errors.New("arr_manual_import: download_id is required")
	}
	requireZeroRejections := paramBool(req.FixedParams, "require_zero_rejections", true)
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_manual_import execute: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	items, _, err := p.fetchManualImportCandidates(ctx, req, downloadID, secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	if len(items) == 0 {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusFailing,
			Summary: "arr_manual_import execute refused: no importable files",
		}, nil
	}
	files := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if requireZeroRejections && len(item.Rejections) > 0 {
			return watcher.RemediationStepResult{
				Passed:  false,
				Status:  watcher.StatusRefused,
				Summary: "arr_manual_import execute refused: item has non-empty rejections",
			}, nil
		}
		f := map[string]any{
			"path":       item.Path,
			"downloadId": downloadID,
		}
		if item.FolderName != "" {
			f["folderName"] = item.FolderName
		}
		if item.SeriesID > 0 {
			f["seriesId"] = item.SeriesID
		}
		if item.MovieID > 0 {
			f["movieId"] = item.MovieID
		}
		if len(item.EpisodeIDs) > 0 {
			f["episodeIds"] = item.EpisodeIDs
		}
		if item.Quality != nil {
			f["quality"] = item.Quality
		}
		if item.Languages != nil {
			f["languages"] = item.Languages
		}
		if item.ReleaseGroup != "" {
			f["releaseGroup"] = item.ReleaseGroup
		}
		files = append(files, f)
	}

	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	if apiVer == "" {
		apiVer = "v3"
	}
	payload := map[string]any{
		"name":       "ManualImport",
		"importMode": "auto",
		"files":      files,
	}
	endpoint := fmt.Sprintf("%s/api/%s/command", baseURL, apiVer)
	status, body, err := p.doArrJSON(ctx, http.MethodPost, endpoint, payload, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	passed := status >= 200 && status < 300
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"download_id": downloadID,
		"file_count":  len(files),
		"status_code": status,
		"response":    string(body),
	}, secrets...)
	st := watcher.StatusOK
	if !passed {
		st = watcher.StatusFailing
	}
	return watcher.RemediationStepResult{
		Passed:       passed,
		Status:       st,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_manual_import submitted %d file(s) (HTTP %d)", len(files), status), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func (p *HTTPPlugin) arrManualImportPostVerify(ctx context.Context, req watcher.RemediationRequest, validated map[string]any) (watcher.RemediationStepResult, error) {
	downloadID := paramString(validated, "download_id")
	if downloadID == "" {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: "arr_manual_import: download_id is required",
		}, errors.New("arr_manual_import: download_id is required")
	}
	baseURL := strings.TrimRight(paramString(req.FixedParams, "base_url"), "/")
	apiVer := paramString(req.FixedParams, "api_version")
	if apiVer == "" {
		apiVer = "v3"
	}
	if baseURL == "" {
		return watcher.RemediationStepResult{}, errors.New("arr_manual_import: base_url is required in fixed_params")
	}
	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.FixedParams, "secret_ref"))
	if err != nil {
		return watcher.RemediationStepResult{}, fmt.Errorf("arr_manual_import postverify: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	endpoint := fmt.Sprintf("%s/api/%s/queue?includeUnknownSeriesItems=false&pageSize=1000", baseURL, apiVer)
	status, body, err := p.doArrJSON(ctx, http.MethodGet, endpoint, nil, paramString(req.FixedParams, "auth_header"), secret, secrets)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(err.Error(), secrets...),
		}, err
	}
	if status != http.StatusOK {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusFailing,
			Summary: watcher.ScrubSummary(fmt.Sprintf("arr_manual_import post-verify queue returned HTTP %d", status), secrets...),
		}, nil
	}

	var records []arrQueueRecord
	var wrapped arrQueueResponse
	var totalRecords int
	if err := json.Unmarshal(body, &wrapped); err == nil && wrapped.Records != nil {
		records = wrapped.Records
		totalRecords = wrapped.TotalRecords
	} else if err := json.Unmarshal(body, &records); err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: "arr_manual_import post-verify failed to decode queue",
		}, err
	}

	for _, rec := range records {
		if strings.EqualFold(rec.DownloadID, downloadID) && isStalledQueueRecord(rec) {
			ev, trunc := watcher.ScrubEvidence(map[string]any{
				"download_id": downloadID,
				"still_in_q":  true,
				"state":       rec.TrackedDownloadState,
			}, secrets...)
			return watcher.RemediationStepResult{
				Passed:       false,
				Status:       watcher.StatusFailing,
				Summary:      watcher.ScrubSummary("arr_manual_import post-verify failed: download still stalled in queue", secrets...),
				EvidenceJSON: ev,
				Truncated:    trunc,
			}, nil
		}
	}

	if totalRecords > len(records) {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"download_id":   downloadID,
			"records_read":  len(records),
			"total_records": totalRecords,
		}, secrets...)
		return watcher.RemediationStepResult{
			Passed:       false,
			Status:       watcher.StatusError,
			Summary:      watcher.ScrubSummary(fmt.Sprintf("arr_manual_import post-verify incomplete: queue returned %d of %d records", len(records), totalRecords), secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc,
		}, nil
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"download_id": downloadID,
		"cleared":     true,
	}, secrets...)
	return watcher.RemediationStepResult{
		Passed:       true,
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary("arr_manual_import post-verify passed: queue cleared", secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func (p *HTTPPlugin) doArrJSON(ctx context.Context, method, targetURL string, payload any, authHeader, secret string, secrets []string) (int, []byte, error) {
	var bodyReader *bytes.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %s", watcher.ScrubError(err, secrets...))
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader == "" {
		authHeader = "X-Api-Key"
	}
	applyAuthHeader(req, authHeader, "", secret)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %s", watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()
	body, _, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read response: %s", watcher.ScrubError(err, secrets...))
	}
	return resp.StatusCode, body, nil
}
