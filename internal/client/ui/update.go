package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultReleasesAPI  = "https://api.github.com/repos/many-question/seancer/releases?per_page=15"
	defaultReleasesPage = "https://github.com/many-question/seancer/releases"
	clientTagPrefix     = "client/v"
	updateCacheTTL      = 10 * time.Minute
)

type updateResult struct {
	CurrentVersion string `json:"current_version"`
	Commit         string `json:"commit,omitempty"`
	LatestVersion  string `json:"latest_version,omitempty"`
	Tag            string `json:"tag,omitempty"`
	ReleaseURL     string `json:"release_url,omitempty"`
	ReleasesURL    string `json:"releases_url"`
	PublishedAt    string `json:"published_at,omitempty"`
	Available      bool   `json:"available"`
	CheckedAt      string `json:"checked_at,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
	ErrorStatus    int    `json:"error_status,omitempty"`
	Error          string `json:"error,omitempty"`
}

type githubRelease struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
}

func parseSemver(raw string) (major, minor, patch int, pre string, ok bool) {
	v := strings.TrimSpace(raw)
	v = strings.TrimPrefix(v, clientTagPrefix)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return 0, 0, 0, "", false
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return 0, 0, 0, "", false
	}
	nums := [3]int{}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return 0, 0, 0, "", false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], pre, true
}

func compareSemver(a, b string) (int, bool) {
	a0, a1, a2, ap, aok := parseSemver(a)
	b0, b1, b2, bp, bok := parseSemver(b)
	if !aok || !bok {
		return 0, false
	}
	for _, pair := range [][2]int{{a0, b0}, {a1, b1}, {a2, b2}} {
		if pair[0] < pair[1] {
			return -1, true
		}
		if pair[0] > pair[1] {
			return 1, true
		}
	}
	switch {
	case ap == bp:
		return 0, true
	case ap == "":
		return 1, true
	case bp == "":
		return -1, true
	case ap < bp:
		return -1, true
	default:
		return 1, true
	}
}

func (s *service) update(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	now := time.Now().UTC()

	s.updateMu.Lock()
	if !force && s.updateCache != nil && now.Sub(s.updateAt) < updateCacheTTL {
		cached := *s.updateCache
		s.updateMu.Unlock()
		send(w, cached)
		return
	}
	s.updateMu.Unlock()

	res := s.fetchLatestRelease(r.Context(), now)
	if res.Error == "" {
		s.updateMu.Lock()
		copyRes := res
		s.updateCache = &copyRes
		s.updateAt = now
		s.updateMu.Unlock()
	}
	send(w, res)
}

func (s *service) fetchLatestRelease(ctx context.Context, now time.Time) updateResult {
	ver := s.version
	if ver == "" {
		ver = "dev"
	}
	out := updateResult{
		CurrentVersion: ver,
		Commit:         s.commit,
		ReleasesURL:    defaultReleasesPage,
		CheckedAt:      now.Format(time.RFC3339),
	}
	endpoint := s.releasesAPI
	if endpoint == "" {
		endpoint = defaultReleasesAPI
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		out.ErrorCode = "update_request"
		out.Error = err.Error()
		return out
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "seancer/"+ver)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		out.ErrorCode = "update_network"
		out.Error = "无法连接 GitHub Releases"
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		out.ErrorCode, out.ErrorStatus = "update_http", resp.StatusCode
		out.Error = fmt.Sprintf("检查更新失败（HTTP %d）", resp.StatusCode)
		return out
	}
	var list []githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&list); err != nil {
		out.ErrorCode = "update_response"
		out.Error = "更新响应格式无效"
		return out
	}
	var best *githubRelease
	var bestVer string
	for i := range list {
		item := &list[i]
		if item.Draft || item.Prerelease || !strings.HasPrefix(item.TagName, clientTagPrefix) {
			continue
		}
		v := strings.TrimPrefix(item.TagName, clientTagPrefix)
		if _, _, _, _, ok := parseSemver(v); !ok {
			continue
		}
		if best == nil {
			best, bestVer = item, v
			continue
		}
		if cmp, ok := compareSemver(v, bestVer); ok && cmp > 0 {
			best, bestVer = item, v
		}
	}
	if best == nil {
		out.ErrorCode = "update_missing"
		out.Error = "未找到正式客户端发布版本"
		return out
	}
	out.LatestVersion = bestVer
	out.Tag = best.TagName
	out.ReleaseURL = best.HTMLURL
	if !strings.HasPrefix(out.ReleaseURL, defaultReleasesPage) {
		out.ReleaseURL = defaultReleasesPage + "/tag/" + best.TagName
	}
	out.PublishedAt = best.PublishedAt
	if cmp, ok := compareSemver(bestVer, ver); ok && cmp > 0 {
		out.Available = true
	}
	return out
}
