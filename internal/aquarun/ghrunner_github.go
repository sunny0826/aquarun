package aquarun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	githubComHost          = "github.com"
	githubComAPIBase       = "https://api.github.com"
	runnerRepoSlug         = "actions/runner"
	maxRunnerAssetBytes    = 512 << 20
	defaultHTTPTimeout     = 5 * time.Minute
	releaseChecksumBytes   = 64
	defaultGitHubRetries   = 3
	defaultGitHubRetryBase = 200 * time.Millisecond
)

type GitHubTarget struct {
	Kind       string `json:"kind"`
	Host       string `json:"host"`
	Scheme     string `json:"scheme"`
	Owner      string `json:"owner,omitempty"`
	Repo       string `json:"repo,omitempty"`
	Enterprise string `json:"enterprise,omitempty"`
	URL        string `json:"url"`
	WebBase    string `json:"web_base"`
	APIBase    string `json:"api_base"`
	DefaultID  string `json:"default_id"`
}

var githubHostnamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$`)

func validateGitHubSegment(seg string) error {
	if seg == "" {
		return errors.New("empty path segment")
	}
	if seg == "." || seg == ".." {
		return fmt.Errorf("invalid path segment %q", seg)
	}
	if len(seg) > 100 {
		return fmt.Errorf("path segment %q is too long", seg)
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("invalid character in GitHub path segment %q", seg)
		}
	}
	return nil
}

func ParseGitHubRunnerURL(rawURL string) (GitHubTarget, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return GitHubTarget{}, errors.New("GitHub runner URL must not be empty")
	}
	redacted := redactURLCredentials(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: %w", redacted, urlParseReason(err))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: only https URLs are supported", redacted)
	}
	if u.User != nil {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: credentials in URL are not allowed", redacted)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: query strings and fragments are not allowed", redacted)
	}
	host := strings.ToLower(strings.TrimSpace(u.Host))
	if host == "" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: missing host", redacted)
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: missing host", redacted)
	}
	if hostname != "::1" && !githubHostnamePattern.MatchString(hostname) {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: invalid host %q", redacted, hostname)
	}
	if scheme == "http" && hostname != "localhost" && hostname != "127.0.0.1" && hostname != "::1" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: http is only allowed for loopback test hosts; use https", redacted)
	}

	path := strings.TrimSpace(u.Path)
	for strings.HasSuffix(path, "/") {
		path = strings.TrimSuffix(path, "/")
	}
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: expected /owner/repo, /org, or /enterprises/<slug>", redacted)
	}
	if strings.Contains(path, "//") {
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: empty path segment", redacted)
	}
	segments := strings.Split(path, "/")
	for _, seg := range segments {
		if err := validateGitHubSegment(seg); err != nil {
			return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: %w", redacted, err)
		}
	}

	webBase := scheme + "://" + host
	target := GitHubTarget{
		Host:    host,
		Scheme:  scheme,
		WebBase: webBase,
	}
	if host == githubComHost {
		target.APIBase = githubComAPIBase
	} else {
		target.APIBase = webBase + "/api/v3"
	}

	switch {
	case len(segments) == 2 && strings.EqualFold(segments[0], "enterprises"):
		target.Kind = "enterprise"
		target.Enterprise = segments[1]
		target.URL = webBase + "/enterprises/" + target.Enterprise
		target.DefaultID = SanitizeRunnerID(target.Enterprise)
	case len(segments) == 2:
		target.Kind = "repo"
		target.Owner = segments[0]
		repo := segments[1]
		if strings.HasSuffix(strings.ToLower(repo), ".git") {
			repo = repo[:len(repo)-4]
		}
		if err := validateGitHubSegment(repo); err != nil {
			return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: %w", redacted, err)
		}
		target.Repo = repo
		target.URL = webBase + "/" + target.Owner + "/" + target.Repo
		target.DefaultID = SanitizeRunnerID(target.Repo)
	case len(segments) == 1 && strings.EqualFold(segments[0], "enterprises"):
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: enterprise URL must be /enterprises/<slug>", redacted)
	case len(segments) == 1:
		target.Kind = "org"
		target.Owner = segments[0]
		target.URL = webBase + "/" + target.Owner
		target.DefaultID = SanitizeRunnerID(target.Owner)
	default:
		return GitHubTarget{}, fmt.Errorf("invalid GitHub URL %q: unsupported path (expected /owner/repo, /org, or /enterprises/<slug>)", redacted)
	}
	return target, nil
}

func (t GitHubTarget) tokenEndpoint(suffix string) string {
	base := strings.TrimRight(t.APIBase, "/")
	switch t.Kind {
	case "repo":
		return fmt.Sprintf("%s/repos/%s/%s/actions/runners/%s", base, t.Owner, t.Repo, suffix)
	case "org":
		return fmt.Sprintf("%s/orgs/%s/actions/runners/%s", base, t.Owner, suffix)
	case "enterprise":
		return fmt.Sprintf("%s/enterprises/%s/actions/runners/%s", base, t.Enterprise, suffix)
	default:
		return ""
	}
}

func (t GitHubTarget) RegistrationTokenEndpoint() string {
	return t.tokenEndpoint("registration-token")
}

func (t GitHubTarget) RemoveTokenEndpoint() string {
	return t.tokenEndpoint("remove-token")
}

func (t GitHubTarget) RunnersListEndpoint() string {
	base := strings.TrimRight(t.APIBase, "/")
	switch t.Kind {
	case "repo":
		return fmt.Sprintf("%s/repos/%s/%s/actions/runners?per_page=100", base, t.Owner, t.Repo)
	case "org":
		return fmt.Sprintf("%s/orgs/%s/actions/runners?per_page=100", base, t.Owner)
	case "enterprise":
		return fmt.Sprintf("%s/enterprises/%s/actions/runners?per_page=100", base, t.Enterprise)
	default:
		return ""
	}
}

func (t GitHubTarget) NewRunnerWebURL() string {
	base := strings.TrimRight(t.WebBase, "/")
	switch t.Kind {
	case "repo":
		return fmt.Sprintf("%s/%s/%s/settings/actions/runners/new", base, t.Owner, t.Repo)
	case "org":
		return fmt.Sprintf("%s/%s/settings/actions/runners/new", base, t.Owner)
	case "enterprise":
		return fmt.Sprintf("%s/enterprises/%s/settings/actions/runners/new", base, t.Enterprise)
	default:
		return ""
	}
}

type RunnerReleaseAsset struct {
	Version string `json:"version"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size,omitempty"`
	GOArch  string `json:"goarch,omitempty"`
}

type GitHubClient struct {
	HTTPClient            *http.Client
	RunnerReleasesAPIBase string
	GHTokenFn             func(host string) (string, error)
	MaxRetries            int
	Sleep                 func(time.Duration)
}

type AuthReadiness struct {
	Ready  bool   `json:"ready"`
	Source string `json:"source,omitempty"`
	Host   string `json:"host"`
	Detail string `json:"detail,omitempty"`
}

type TokenOptions struct {
	Token     string
	FromStdin bool
	Stdin     io.Reader
	Getenv    func(string) string
}

func (o TokenOptions) getenv(key string) string {
	if o.Getenv != nil {
		return o.Getenv(key)
	}
	return os.Getenv(key)
}

func (c *GitHubClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (c *GitHubClient) maxRetries() int {
	if c != nil && c.MaxRetries > 0 {
		return c.MaxRetries
	}
	return defaultGitHubRetries
}

func (c *GitHubClient) sleep(d time.Duration) {
	if c != nil && c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func isRetryableGitHubGatewayStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func isRetryableTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func (c *GitHubClient) doWithRetry(newReq func() (*http.Request, error), retryGatewayStatus bool) (*http.Response, error) {
	attempts := c.maxRetries() + 1
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient().Do(req)
		if err == nil {
			if retryGatewayStatus && isRetryableGitHubGatewayStatus(resp.StatusCode) && attempt < attempts-1 {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				c.sleep(defaultGitHubRetryBase << attempt)
				continue
			}
			return resp, nil
		}
		lastErr = err
		if !isRetryableTransportErr(err) || attempt == attempts-1 {
			break
		}
		c.sleep(defaultGitHubRetryBase << attempt)
	}
	return nil, lastErr
}

func (c *GitHubClient) releasesBase() string {
	if c != nil && strings.TrimSpace(c.RunnerReleasesAPIBase) != "" {
		return strings.TrimRight(strings.TrimSpace(c.RunnerReleasesAPIBase), "/")
	}
	return githubComAPIBase
}

func ghCLIToken(host string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", host).Output()
	if err != nil {
		return "", fmt.Errorf("gh auth token --hostname %s failed", host)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("gh auth token --hostname %s returned an empty token", host)
	}
	return tok, nil
}

func (c *GitHubClient) autoToken(host string) (token, source string, err error) {
	return c.autoTokenWithEnv(host, os.Getenv)
}

func (c *GitHubClient) autoTokenWithEnv(host string, getenv func(string) string) (token, source string, err error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if c != nil && c.GHTokenFn != nil {
		tok, err := c.GHTokenFn(host)
		if err != nil {
			return "", "", err
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return "", "", fmt.Errorf("no GitHub token available for %s", host)
		}
		return tok, "token_provider", nil
	}
	if strings.EqualFold(strings.TrimSpace(host), "github.com") {
		if v := strings.TrimSpace(getenv("GITHUB_TOKEN")); v != "" {
			return v, "env:GITHUB_TOKEN", nil
		}
		if v := strings.TrimSpace(getenv("GH_TOKEN")); v != "" {
			return v, "env:GH_TOKEN", nil
		}
	} else {
		if v := strings.TrimSpace(getenv("GH_ENTERPRISE_TOKEN")); v != "" {
			return v, "env:GH_ENTERPRISE_TOKEN", nil
		}
		if v := strings.TrimSpace(getenv("GITHUB_ENTERPRISE_TOKEN")); v != "" {
			return v, "env:GITHUB_ENTERPRISE_TOKEN", nil
		}
	}
	if tok, err := ghCLIToken(host); err == nil && tok != "" {
		return tok, "gh-cli", nil
	}
	if strings.EqualFold(strings.TrimSpace(host), "github.com") {
		return "", "", fmt.Errorf("no GitHub token available for %s (set GITHUB_TOKEN/GH_TOKEN or run 'gh auth login --hostname %s')", host, host)
	}
	return "", "", fmt.Errorf("no GitHub token available for %s (set GH_ENTERPRISE_TOKEN or run 'gh auth login --hostname %s')", host, host)
}

func setGitHubHeaders(req *http.Request, token string) {
	req.Header.Set("User-Agent", "aquarun/"+Version)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
}

func (c *GitHubClient) getBytes(rawURL string, accept string) ([]byte, error) {
	resp, err := c.doWithRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "aquarun/"+Version)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		return req, nil
	}, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GET %s: HTTP %d (%s)", rawURL, resp.StatusCode, firstLine(string(snippet)))
	}
	return io.ReadAll(resp.Body)
}

var sha256HexPattern = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)

func normalizeSHA256(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) != releaseChecksumBytes {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

func sha256FromReleaseBody(body, filename string) string {
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, filename) {
			continue
		}
		if match := sha256HexPattern.FindString(line); match != "" {
			return strings.ToLower(match)
		}
	}
	return ""
}

func (c *GitHubClient) ResolveRunnerRelease(version, goarch string) (RunnerReleaseAsset, error) {
	arch := ""
	switch goarch {
	case "arm64":
		arch = "osx-arm64"
	case "amd64":
		arch = "osx-x64"
	default:
		return RunnerReleaseAsset{}, fmt.Errorf("unsupported architecture %q for actions/runner (expected arm64 or amd64)", goarch)
	}
	ver := strings.TrimSpace(version)
	apiURL := ""
	if ver == "" || strings.EqualFold(ver, "latest") {
		apiURL = c.releasesBase() + "/repos/" + runnerRepoSlug + "/releases/latest"
	} else {
		if !strings.HasPrefix(ver, "v") {
			ver = "v" + ver
		}
		apiURL = c.releasesBase() + "/repos/" + runnerRepoSlug + "/releases/tags/" + url.PathEscape(ver)
	}
	tok, _, tokErr := c.autoToken(githubComHost)
	resp, err := c.doWithRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		if tokErr == nil {
			setGitHubHeaders(req, tok)
		} else {
			setGitHubHeaders(req, "")
		}
		return req, nil
	}, true)
	if err != nil {
		return RunnerReleaseAsset{}, fmt.Errorf("query actions/runner release: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return RunnerReleaseAsset{}, fmt.Errorf("read actions/runner release response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return RunnerReleaseAsset{}, fmt.Errorf("query actions/runner release: HTTP %d (%s)", resp.StatusCode, firstLine(string(raw)))
	}
	var release struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Digest             string `json:"digest"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		return RunnerReleaseAsset{}, fmt.Errorf("parse actions/runner release response: %w", err)
	}
	tag := strings.TrimSpace(release.TagName)
	if tag == "" && ver != "" && !strings.EqualFold(ver, "latest") {
		tag = ver
	}
	if tag == "" {
		return RunnerReleaseAsset{}, errors.New("actions/runner release response is missing tag_name")
	}
	versionNoV := strings.TrimPrefix(tag, "v")
	wantName := fmt.Sprintf("actions-runner-%s-%s.tar.gz", arch, versionNoV)

	choose := func(pred func(name string) bool) (string, string, string, int64, bool) {
		for _, a := range release.Assets {
			if pred(a.Name) {
				return a.Name, a.BrowserDownloadURL, a.Digest, a.Size, true
			}
		}
		return "", "", "", 0, false
	}
	name, downloadURL, digest, size, ok := choose(func(n string) bool { return n == wantName })
	if !ok {
		name, downloadURL, digest, size, ok = choose(func(n string) bool {
			return strings.Contains(n, arch) && strings.HasSuffix(n, ".tar.gz")
		})
	}
	if !ok {
		return RunnerReleaseAsset{}, fmt.Errorf("actions/runner release %s has no asset for %s", tag, arch)
	}
	if strings.TrimSpace(downloadURL) == "" {
		return RunnerReleaseAsset{}, fmt.Errorf("actions/runner asset %s is missing a download URL", name)
	}
	sha := normalizeSHA256(digest)
	if sha == "" {
		sha = sha256FromReleaseBody(release.Body, name)
	}
	if sha == "" {
		return RunnerReleaseAsset{}, fmt.Errorf("SHA-256 checksum unavailable for %s; refusing to download unverified runner", name)
	}
	return RunnerReleaseAsset{
		Version: tag,
		Name:    name,
		URL:     downloadURL,
		SHA256:  sha,
		Size:    size,
		GOArch:  goarch,
	}, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *GitHubClient) DownloadAndVerifyRunner(cacheDir string, asset RunnerReleaseAsset) (string, []byte, error) {
	if strings.TrimSpace(cacheDir) == "" {
		return "", nil, errors.New("runner cache directory must not be empty")
	}
	name := strings.TrimSpace(asset.Name)
	if name == "" || filepath.Base(name) != name || filepath.IsAbs(name) || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return "", nil, fmt.Errorf("invalid runner asset filename %q", asset.Name)
	}
	wantSHA := normalizeSHA256(asset.SHA256)
	if wantSHA == "" {
		return "", nil, fmt.Errorf("invalid SHA-256 checksum for %s", name)
	}
	if strings.TrimSpace(asset.URL) == "" {
		return "", nil, fmt.Errorf("missing download URL for %s", name)
	}
	cachePath := filepath.Join(cacheDir, name)
	if raw, err := os.ReadFile(cachePath); err == nil {
		if sha256Hex(raw) == wantSHA {
			return cachePath, raw, nil
		}
		_ = os.Remove(cachePath)
	}

	var data []byte
	attempts := c.maxRetries() + 1
	var dlErr error
	for attempt := 0; attempt < attempts; attempt++ {
		resp, err := c.doWithRetry(func() (*http.Request, error) {
			req, err := http.NewRequest(http.MethodGet, asset.URL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "aquarun/"+Version)
			req.Header.Set("Accept", "application/octet-stream")
			return req, nil
		}, true)
		if err != nil {
			return "", nil, fmt.Errorf("download %s: %w", name, err)
		}
		if resp.StatusCode != http.StatusOK {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return "", nil, fmt.Errorf("download %s: HTTP %d (%s)", name, resp.StatusCode, firstLine(string(snippet)))
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRunnerAssetBytes+1))
		_ = resp.Body.Close()
		if readErr == nil {
			data = raw
			dlErr = nil
			break
		}
		dlErr = fmt.Errorf("read %s download: %w", name, readErr)
		if attempt < attempts-1 && isRetryableTransportErr(readErr) {
			c.sleep(defaultGitHubRetryBase << attempt)
			continue
		}
		return "", nil, dlErr
	}
	if dlErr != nil {
		return "", nil, dlErr
	}
	if len(data) > maxRunnerAssetBytes {
		return "", nil, fmt.Errorf("runner asset %s exceeds %d bytes limit", name, maxRunnerAssetBytes)
	}
	gotSHA := sha256Hex(data)
	if gotSHA != wantSHA {
		return "", nil, fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", name, wantSHA, gotSHA)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(cacheDir, "."+name+".tmp.*")
	if err != nil {
		return "", nil, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", nil, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		return "", nil, err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		return "", nil, err
	}
	cleanup = false
	return cachePath, data, nil
}

func validateRunnerToken(token string) (string, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return "", errors.New("runner token is empty")
	}
	if len(trimmed) > 4096 {
		return "", errors.New("runner token is too long")
	}
	if strings.ContainsAny(trimmed, "\r\n\t ") {
		return "", errors.New("runner token contains whitespace")
	}
	return trimmed, nil
}

func (c *GitHubClient) ResolveRunnerToken(target GitHubTarget, kind string, opts TokenOptions) (string, string, error) {
	endpoint := ""
	switch kind {
	case "registration":
		endpoint = target.RegistrationTokenEndpoint()
	case "remove":
		endpoint = target.RemoveTokenEndpoint()
	default:
		return "", "", fmt.Errorf("unknown runner token kind %q (expected registration or remove)", kind)
	}
	if endpoint == "" {
		return "", "", fmt.Errorf("cannot build %s token endpoint for target %s", kind, target.URL)
	}

	if opts.FromStdin {
		in := opts.Stdin
		if in == nil {
			in = os.Stdin
		}
		raw, err := io.ReadAll(io.LimitReader(in, 8192))
		if err != nil {
			return "", "", fmt.Errorf("read runner token from stdin: %w", err)
		}
		tok, err := validateRunnerToken(string(raw))
		if err != nil {
			return "", "", err
		}
		return tok, "stdin", nil
	}
	if tok := strings.TrimSpace(opts.getenv("AQUARUN_RUNNER_TOKEN")); tok != "" {
		clean, err := validateRunnerToken(tok)
		if err != nil {
			return "", "", fmt.Errorf("AQUARUN_RUNNER_TOKEN: %w", err)
		}
		return clean, "env:AQUARUN_RUNNER_TOKEN", nil
	}
	if tok := strings.TrimSpace(opts.Token); tok != "" {
		clean, err := validateRunnerToken(tok)
		if err != nil {
			return "", "", fmt.Errorf("--token: %w", err)
		}
		return clean, "flag:--token", nil
	}

	ghToken, _, err := c.autoTokenWithEnv(target.Host, opts.getenv)
	if err != nil {
		return "", "", fmt.Errorf("mint runner %s token via GitHub API: %w", kind, err)
	}
	resp, err := c.doWithRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader([]byte("{}")))
		if err != nil {
			return nil, err
		}
		setGitHubHeaders(req, ghToken)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}, false)
	if err != nil {
		return "", "", fmt.Errorf("mint runner %s token: %w", kind, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("read runner %s token response: %w", kind, err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", "", fmt.Errorf("mint runner %s token via %s: HTTP %d (%s)", kind, endpoint, resp.StatusCode, firstLine(string(raw)))
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", "", fmt.Errorf("parse runner %s token response: %w", kind, err)
	}
	tok, err := validateRunnerToken(payload.Token)
	if err != nil {
		return "", "", fmt.Errorf("GitHub API returned an invalid runner %s token: %w", kind, err)
	}
	return tok, "github_api", nil
}

func (c *GitHubClient) ProbeAuthReadiness(target GitHubTarget) AuthReadiness {
	probe := AuthReadiness{Host: target.Host}
	tok, source, err := c.autoToken(target.Host)
	if err == nil && strings.TrimSpace(tok) != "" {
		probe.Ready = true
		probe.Source = source
		probe.Detail = fmt.Sprintf("automatic runner token minting available for %s via %s", target.Host, source)
		return probe
	}
	if err != nil {
		probe.Detail = firstLine(err.Error())
	} else {
		probe.Detail = fmt.Sprintf("no GitHub credentials found; run 'gh auth login --hostname %s' or set GITHUB_TOKEN", target.Host)
	}
	return probe
}

type RemoteRunnerInfo struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	OS     string   `json:"os,omitempty"`
	Status string   `json:"status"`
	Busy   bool     `json:"busy"`
	Labels []string `json:"labels,omitempty"`
}

func (c *GitHubClient) ListRemoteRunners(target GitHubTarget, opts TokenOptions) ([]RemoteRunnerInfo, error) {
	endpoint := target.RunnersListEndpoint()
	if endpoint == "" {
		return nil, fmt.Errorf("cannot build runners endpoint for target %s", target.URL)
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		var err error
		token, _, err = c.autoTokenWithEnv(target.Host, opts.getenv)
		if err != nil {
			return nil, err
		}
	}
	resp, err := c.doWithRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		setGitHubHeaders(req, token)
		return req, nil
	}, true)
	if err != nil {
		return nil, fmt.Errorf("list remote runners: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read remote runners response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list remote runners via %s: HTTP %d (%s)", endpoint, resp.StatusCode, firstLine(string(raw)))
	}
	var payload struct {
		TotalCount int `json:"total_count"`
		Runners    []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			OS     string `json:"os"`
			Status string `json:"status"`
			Busy   bool   `json:"busy"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		} `json:"runners"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("parse remote runners response: %w", err)
	}
	out := make([]RemoteRunnerInfo, 0, len(payload.Runners))
	for _, item := range payload.Runners {
		info := RemoteRunnerInfo{
			ID:     item.ID,
			Name:   item.Name,
			OS:     item.OS,
			Status: item.Status,
			Busy:   item.Busy,
		}
		for _, label := range item.Labels {
			if name := strings.TrimSpace(label.Name); name != "" {
				info.Labels = append(info.Labels, name)
			}
		}
		out = append(out, info)
	}
	return out, nil
}
