package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/king-ly01/lyon-business/internal/i18n"
)

var releaseAPIURL = "https://api.github.com/repos/king-ly01/lyon-business/releases/latest"
var executablePath = os.Executable

const (
	releaseCheckTimeout    = 30 * time.Second
	releaseDownloadTimeout = 5 * time.Minute
	maxReleaseMetadataSize = 1 << 20
	maxReleaseBinarySize   = 256 << 20
)

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Body    string        `json:"body"`
	Assets  []githubAsset `json:"assets"`
}

func summarizeReleaseNotes(body string) string {
	var lines []string
	total := 0
	for _, raw := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || (strings.HasPrefix(trimmed, "<!--") && strings.HasSuffix(trimmed, "-->")) || strings.HasPrefix(trimmed, "min_version") {
			continue
		}
		var clean strings.Builder
		n := 0
		for _, r := range trimmed {
			if r >= 0x20 || r == '\t' {
				clean.WriteRune(r)
				n++
				if n >= 120 {
					break
				}
			}
		}
		s := clean.String()
		if s == "" {
			continue
		}
		if total+len([]rune(s)) > 480 || len(lines) >= 6 {
			lines = append(lines, "…")
			break
		}
		total += len([]rune(s))
		lines = append(lines, s)
	}
	return strings.Join(lines, "\n")
}

type githubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func (r githubRelease) downloadable(name string) (githubAsset, error) {
	for _, asset := range r.Assets {
		if asset.Name != name {
			continue
		}
		if asset.BrowserDownloadURL == "" {
			return githubAsset{}, fmt.Errorf("release %s asset %s has no download URL", r.TagName, name)
		}
		return asset, nil
	}
	return githubAsset{}, fmt.Errorf("release %s has no %s asset", r.TagName, name)
}

func (a *app) cmdUpdate(arg string) error {
	raw := strings.TrimSpace(arg)
	apply := strings.EqualFold(raw, "apply")
	check := strings.EqualFold(raw, "check")
	if raw != "" && !apply && !check {
		return fmt.Errorf("unknown argument %q (usage: /update [check|apply])", raw)
	}

	if apply {
		a.startAsyncUpdateApply()
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.signals.setCancel(cancel)
	defer func() {
		a.signals.clearCancel()
		cancel()
	}()
	var err error
	if check {
		_, _, _, _, _, err = a.checkReleaseMeta(ctx, a.stdout)
	} else {
		err = a.updateRelease(ctx, false)
	}
	if err != nil && ctx.Err() != nil {
		fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
		return nil
	}
	return err
}

func (a *app) updateBaseContext() context.Context {
	if a.updateCtx != nil {
		return a.updateCtx
	}
	return context.Background()
}

func (a *app) startAsyncUpdateApply() {
	fmt.Fprintln(a.stdout, "Checking for updates in background...")
	baseCtx := a.updateBaseContext()
	a.updateWG.Add(1)
	go func() {
		defer a.updateWG.Done()
		var out strings.Builder
		rel, latest, binary, sums, upToDate, err := a.checkReleaseMeta(baseCtx, &out)
		_ = rel
		if err != nil {
			if baseCtx.Err() != nil {
				out.WriteString(i18n.T(a.lang, "cancelled") + "\n")
			} else {
				out.WriteString(err.Error() + "\n")
			}
			a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
			return
		}
		if upToDate {
			a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
			return
		}
		if err := a.installReleaseTo(baseCtx, &out, binary, sums); err != nil {
			if baseCtx.Err() != nil {
				out.WriteString(i18n.T(a.lang, "cancelled") + "\n")
			} else {
				out.WriteString(err.Error() + "\n")
			}
			a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
			return
		}
		fmt.Fprintf(&out, "Updated Lyon Business %s -> %s. Restart Lyon Business to use the new version.", Version, latest)
		a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
	}()
}

func (a *app) startAsyncInstallConfirmed(latest string, binary, sums githubAsset) {
	fmt.Fprintf(a.stdout, "Downloading %s in background...\n", binary.Name)
	baseCtx := a.updateBaseContext()
	a.updateWG.Add(1)
	go func() {
		defer a.updateWG.Done()
		var out strings.Builder
		if err := a.installReleaseTo(baseCtx, &out, binary, sums); err != nil {
			if baseCtx.Err() != nil {
				out.WriteString(i18n.T(a.lang, "cancelled") + "\n")
			} else {
				out.WriteString(err.Error() + "\n")
			}
			a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
			return
		}
		fmt.Fprintf(&out, "Updated Lyon Business %s -> %s. Restart Lyon Business to use the new version.", Version, latest)
		a.enqueueNotice(strings.TrimRight(out.String(), "\n"))
	}()
}

func (a *app) checkReleaseMeta(ctx context.Context, out io.Writer) (githubRelease, string, githubAsset, githubAsset, bool, error) {
	fmt.Fprintln(out, "Checking for updates...")
	rel, err := fetchRelease(ctx)
	if err != nil {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, err
	}
	latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	if latest == "" {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, errors.New("release metadata has no tag_name")
	}
	version, err := releaseVersion(latest)
	if err != nil {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, err
	}
	installed, err := releaseVersion(Version)
	if err != nil {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, err
	}

	fmt.Fprintf(out, "Latest release: %s (installed %s)\n", rel.TagName, Version)
	switch slices.Compare(version, installed) {
	case 0:
		fmt.Fprintln(out, "Lyon Business is up to date.")
		return rel, latest, githubAsset{}, githubAsset{}, true, nil
	case -1:
		fmt.Fprintf(out, "Installed %s is newer than release %s.\n", Version, latest)
		return rel, latest, githubAsset{}, githubAsset{}, true, nil
	}

	assetName := "lyon-business-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		assetName += ".exe"
	}
	binary, err := rel.downloadable(assetName)
	if err != nil {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, err
	}
	sums, err := rel.downloadable("SHA256SUMS")
	if err != nil {
		return githubRelease{}, "", githubAsset{}, githubAsset{}, false, err
	}

	fmt.Fprintf(out, "Update available: %s -> %s\n", Version, latest)
	if notes := summarizeReleaseNotes(rel.Body); notes != "" {
		fmt.Fprintf(out, "Release notes:\n%s\n", notes)
	}
	if binary.Size > 0 {
		fmt.Fprintf(out, "Asset: %s (%.1f MB)\n", assetName, float64(binary.Size)/(1<<20))
	} else {
		fmt.Fprintf(out, "Asset: %s\n", assetName)
	}
	return rel, latest, binary, sums, false, nil
}

func (a *app) updateRelease(ctx context.Context, apply bool) error {
	_, latest, binary, sums, upToDate, err := a.checkReleaseMeta(ctx, a.stdout)
	if err != nil || upToDate {
		return err
	}

	if !apply {
		if a.term == nil || !a.term.TTY() {
			fmt.Fprintln(a.stdout, "Run /update apply to install.")
			return nil
		}
		confirm, err := a.confirmAction("Install " + latest)
		if err != nil {
			return err
		}
		if !confirm {
			fmt.Fprintln(a.stdout, i18n.T(a.lang, "cancelled"))
			return nil
		}
		a.startAsyncInstallConfirmed(latest, binary, sums)
		return nil
	}

	if err := a.installReleaseTo(ctx, a.stdout, binary, sums); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "Updated Lyon Business %s -> %s. Restart Lyon Business to use the new version.\n", Version, latest)
	return nil
}

func (a *app) installReleaseTo(ctx context.Context, out io.Writer, binary, sums githubAsset) error {
	if binary.Size > maxReleaseBinarySize {
		return fmt.Errorf("release asset %s exceeds maximum size (%d bytes)", binary.Name, binary.Size)
	}
	exePath, err := executablePath()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	info, err := os.Stat(exePath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", exePath, err)
	}
	perm := info.Mode().Perm()
	if perm&0o100 == 0 {
		perm |= 0o755
	}
	sumsData, err := releaseGetBytes(ctx, sums.BrowserDownloadURL, "application/octet-stream")
	if err != nil {
		return fmt.Errorf("download SHA256SUMS: %w", err)
	}
	want, ok := checksumFor(sumsData, binary.Name)
	if !ok {
		return fmt.Errorf("SHA256SUMS has no entry for %s", binary.Name)
	}

	tmp, err := os.CreateTemp(filepath.Dir(exePath), ".lyon-business-update-*")
	if err != nil {
		return fmt.Errorf("stage update next to %s: %w", exePath, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	fmt.Fprintf(out, "Downloading %s...\n", binary.Name)
	err = stageRelease(ctx, tmp, binary, want, perm)
	if closeErr := tmp.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		old := tmpPath + ".previous"
		if err := os.Rename(exePath, old); err != nil {
			return fmt.Errorf("stage current executable: %w", err)
		}
		if err := os.Rename(tmpPath, exePath); err != nil {
			return errors.Join(err, os.Rename(old, exePath))
		}
		if err := os.Remove(old); err != nil {
			fmt.Fprintf(out, "Previous binary may be removed after exit: %s\n", old)
		}
	} else if err := os.Rename(tmpPath, exePath); err != nil {
		return fmt.Errorf("replace %s: %w", exePath, err)
	}
	fmt.Fprintf(out, "Verified SHA256 %s\nInstalled to %s\n", want, exePath)
	return nil
}

func stageRelease(ctx context.Context, tmp *os.File, binary githubAsset, want string, mode os.FileMode) error {
	limit := int64(maxReleaseBinarySize)
	if binary.Size > 0 && binary.Size < maxReleaseBinarySize {
		// Allow +1 byte so MaxBytesReader does not error when EOF arrives on a follow-up Read.
		limit = binary.Size + 1
	}
	hash := sha256.New()
	n, err := releaseGet(ctx, binary.BrowserDownloadURL, "application/octet-stream", releaseDownloadTimeout, limit, io.MultiWriter(tmp, hash))
	if err != nil {
		return fmt.Errorf("download %s: %w", binary.Name, err)
	}
	if binary.Size > 0 && n != binary.Size {
		return fmt.Errorf("download %s: size mismatch (expected %d bytes, got %d)", binary.Name, binary.Size, n)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("SHA256 mismatch for %s: expected %s, got %s", binary.Name, want, got)
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	return tmp.Sync()
}

func fetchRelease(ctx context.Context) (githubRelease, error) {
	var rel githubRelease
	data, err := releaseGetBytes(ctx, releaseAPIURL, "application/vnd.github+json")
	if err != nil {
		return rel, fmt.Errorf("check for updates: %w", err)
	}
	if err := json.Unmarshal(data, &rel); err != nil {
		return rel, fmt.Errorf("parse release metadata: %w", err)
	}
	return rel, nil
}

func releaseGetBytes(ctx context.Context, url, accept string) ([]byte, error) {
	var data bytes.Buffer
	_, err := releaseGet(ctx, url, accept, releaseCheckTimeout, maxReleaseMetadataSize, &data)
	return data.Bytes(), err
}

func releaseGet(ctx context.Context, url, accept string, timeout time.Duration, limit int64, dst io.Writer) (int64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "lyon-business/"+Version)
	client := newUpdateHTTPClient()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, classifyUpdateTimeoutError(ctx, reqCtx, timeout, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail := ""
		if snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512)); len(snippet) > 0 {
			detail = ": " + collapsePreview(string(snippet))
		}
		return 0, fmt.Errorf("GET %s: %s%s", url, resp.Status, detail)
	}
	var body io.Reader = resp.Body
	if limit > 0 {
		body = http.MaxBytesReader(nil, resp.Body, limit)
	}
	n, err := io.Copy(dst, body)
	if err != nil {
		return n, classifyUpdateTimeoutError(ctx, reqCtx, timeout, err)
	}
	return n, nil
}

// classifyUpdateTimeoutError inspects reqCtx before net.Error because
// net.Dialer wraps os.ErrDeadlineExceeded when the connect timeout fires,
// which otherwise matches context.DeadlineExceeded.
func classifyUpdateTimeoutError(parentCtx, reqCtx context.Context, overallTimeout time.Duration, err error) error {
	if err == nil {
		return nil
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return err
	}
	if reqCtx != nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("download/request timed out after %s: %w", overallTimeout, err)
	}
	lower := strings.ToLower(err.Error())
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Timeout() && opErr.Op == "dial" {
		return fmt.Errorf("connection timed out after %s: %w", updateDialTimeout, err)
	}
	if strings.Contains(lower, "tls handshake timeout") {
		return fmt.Errorf("TLS handshake timed out after %s: %w", updateTLSHandshakeTimeout, err)
	}
	if strings.Contains(lower, "timeout awaiting response headers") {
		return fmt.Errorf("response headers timed out after %s: %w", updateResponseHeaderTimeout, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("network timeout (%s): %w", updateDialTimeout, err)
	}
	return err
}

func checksumFor(sums []byte, name string) (string, bool) {
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || filepath.Base(strings.TrimPrefix(fields[1], "*")) != name {
			continue
		}
		sum := strings.ToLower(fields[0])
		if len(sum) != 64 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		return sum, true
	}
	return "", false
}

func releaseVersion(tag string) ([]int, error) {
	parts := strings.Split(tag, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid release version %q", tag)
	}
	version := make([]int, 3)
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return nil, fmt.Errorf("invalid release version %q", tag)
		}
		version[i] = n
	}
	return version, nil
}
