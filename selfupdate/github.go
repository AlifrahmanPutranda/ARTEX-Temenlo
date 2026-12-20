package selfupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Repo is the release source. Hard-coded rather than configurable: a
// configurable update source would give anyone who can edit configuration a
// remote code execution channel, which a penetration testing platform must
// not expose.
const Repo = "AlifrahmanPutranda/ARTEX-Temenlo"

// GitHubTokenEnv is read only by the backend process; the token is never passed
// through the frontend or the configuration API. Optional, needed only when the
// release repository is private.
const GitHubTokenEnv = "ARTEX_UPDATE_GITHUB_TOKEN"

// latestURL is GitHub's "latest stable release" endpoint. It skips prereleases
// and drafts automatically.
const latestURL = "https://api.github.com/repos/" + Repo + "/releases/latest"

// allowedHosts restricts where the update chain may connect. Together with
// checkRedirect, any hop redirected outside this list fails immediately: the
// first guard against DNS poisoning / MITM swapping the binary, with SHA256SUMS
// verification as the second.
var allowedHosts = map[string]bool{
	"api.github.com":                       true,
	"github.com":                           true,
	"objects.githubusercontent.com":        true, // where release assets are actually served from
	"release-assets.githubusercontent.com": true,
	"raw.githubusercontent.com":            true,
}

// releaseToken caches the token read from the environment in main, before the
// server seals and scrubs secret environment variables. Tests (and callers
// that never call SetGitHubToken) fall back to reading GitHubTokenEnv.
var (
	releaseTokenMu sync.RWMutex
	releaseToken   string
)

// SetGitHubToken caches the release API token for the lifetime of the process.
// Call it once at startup before the environment is sealed or scrubbed.
func SetGitHubToken(token string) {
	releaseTokenMu.Lock()
	releaseToken = strings.TrimSpace(token)
	releaseTokenMu.Unlock()
}

func updateToken() string {
	releaseTokenMu.RLock()
	t := releaseToken
	releaseTokenMu.RUnlock()
	if t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv(GitHubTokenEnv))
}

// Release mirrors the GitHub Release fields we care about.
type Release struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	Assets      []Asset   `json:"assets"`
}

// Asset is one file attached to a Release.
type Asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	APIURL string `json:"url"`
	Size   int64  `json:"size"`
}

// Assets on private repositories must be downloaded through the Release Asset
// API with authentication.
func (a Asset) downloadURL() string {
	if a.APIURL != "" {
		return a.APIURL
	}
	return a.URL
}

// setUpdateAuth only sends the token to the fixed release repository's HTTPS
// API. When an asset redirects to GitHub object storage the signed URL is used
// and Authorization must not be forwarded.
func setUpdateAuth(req *http.Request) {
	req.Header.Del("Authorization")
	u := req.URL
	if u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "api.github.com") ||
		(u.Port() != "" && u.Port() != "443") || u.User != nil ||
		!strings.HasPrefix(strings.ToLower(u.EscapedPath()), strings.ToLower("/repos/"+Repo+"/releases/")) {
		return
	}
	if token := updateToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// NewClient builds an HTTP client that only trusts GitHub hosts. An empty
// proxy means a direct connection.
//
// Deliberately does not reuse the default transport: the update chain must
// enforce TLS with certificate verification, unaffected by InsecureSkipVerify
// or similar settings elsewhere.
func NewClient(proxy string) *http.Client {
	tr := &http.Transport{
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	if p := strings.TrimSpace(proxy); p != "" {
		if pu, err := url.Parse(p); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   30 * time.Minute, // downloading the whole archive; no per-request timeout
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if err := checkURL(req.URL); err != nil {
				return err
			}
			setUpdateAuth(req)
			return nil
		},
	}
}

// checkURL enforces HTTPS and the host allowlist.
func checkURL(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS URL: %s", u.Scheme+"://"+u.Host)
	}
	if !allowedHosts[strings.ToLower(u.Hostname())] {
		return fmt.Errorf("refusing non-GitHub host: %s", u.Hostname())
	}
	return nil
}

// FetchLatest queries the latest stable release.
func FetchLatest(ctx context.Context, c *http.Client) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return nil, err
	}
	if err := checkURL(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "artex-selfupdate")
	setUpdateAuth(req)

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to reach GitHub (configure the global proxy in system settings): %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("GitHub authentication failed; check the backend environment variable %s", GitHubTokenEnv)
	case resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("GitHub denied access: check the token's repository Contents read permission or the API rate limit")
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub API rate limit exceeded; try again later")
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("repository %s is not accessible or has no published stable release; for a private repository set %s on the backend (Contents read permission)", Repo, GitHubTokenEnv)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub returned %d", resp.StatusCode)
	}

	var rel Release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("failed to parse release: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, fmt.Errorf("release is missing a tag")
	}
	return &rel, nil
}

// AssetName returns the release archive name for the current platform,
// matching build.sh package_binary: artex-<version>-<os>-<arch>.zip (without
// the leading v on the version).
func AssetName(tag, goos, goarch string) string {
	return fmt.Sprintf("artex-%s-%s-%s.zip", strings.TrimPrefix(tag, "v"), goos, goarch)
}

// FindAsset locates an asset by name in the Release.
func (r *Release) FindAsset(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return Asset{}, false
}
