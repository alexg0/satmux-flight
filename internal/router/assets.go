package router

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// These are variables so tests can serve the downloads from a local server.
var (
	SingboxBase = "https://github.com/SagerNet/sing-box/releases/download"
	ReleaseBase = "https://github.com/alexg0/satmux-flight/releases/download"
	HTTPClient  = &http.Client{Timeout: 15 * time.Minute}
)

// maxDownload bounds every download, so a wrong URL cannot fill the Mac's memory.
const maxDownload = 200 << 20

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if len(b) > maxDownload {
		return nil, fmt.Errorf("download %s is larger than %d MB", url, maxDownload>>20)
	}
	return b, nil
}

// SHA256 is the hex digest of b.
func SHA256(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// SingboxPackage names the sing-box package for an OpenWrt package architecture, such as aarch64_cortex-a53,
// and the SHA-256 it must have.
func SingboxPackage(arch string) (name, sha string, err error) {
	sha, ok := SingboxSHA256[arch]
	if !ok {
		return "", "", fmt.Errorf("SagerNet publishes no sing-box %s package for the architecture %q", SingboxVersion, arch)
	}
	return fmt.Sprintf("sing-box_%s_openwrt_%s.ipk", SingboxVersion, arch), sha, nil
}

// FetchSingbox downloads the package for arch and checks its SHA-256 against the digest compiled in. A file the
// caller already has is checked the same way.
func FetchSingbox(ctx context.Context, arch string, have []byte) ([]byte, error) {
	name, sha, err := SingboxPackage(arch)
	if err != nil {
		return nil, err
	}
	ipk := have
	if ipk == nil {
		if ipk, err = download(ctx, fmt.Sprintf("%s/v%s/%s", SingboxBase, SingboxVersion, name)); err != nil {
			return nil, err
		}
	}
	if got := SHA256(ipk); got != sha {
		return nil, fmt.Errorf("%s has SHA-256 %s, not the %s this program expects; nothing was copied to the router", name, got, sha)
	}
	return ipk, nil
}

// SingboxPayload takes the sing-box program and its licence out of an .ipk and repacks just those as a .tar.gz.
// The package itself is never installed: it depends on firewall4, which the router's fw3 firmware does not
// have, and opkg would refuse it.
func SingboxPayload(ipk []byte) ([]byte, error) {
	data, err := tarMember(ipk, "data.tar.gz")
	if err != nil {
		return nil, fmt.Errorf("the sing-box package has no data: %w", err)
	}
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	want := map[string]int64{"usr/bin/sing-box": 0o755, "usr/share/licenses/sing-box/LICENSE": 0o644}
	found := 0
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		mode, ok := want[name]
		if !ok || h.Typeflag != tar.TypeReg {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: h.Size, ModTime: time.Unix(0, 0)}); err != nil {
			return nil, err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return nil, err
		}
		found++
	}
	if found != len(want) {
		return nil, errors.New("the sing-box package lacks the program or its licence")
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// tarMember returns the named member of a gzip-compressed tar (an .ipk is one).
func tarMember(archive []byte, name string) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("no %s inside", name)
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimPrefix(h.Name, "./") == name {
			return io.ReadAll(io.LimitReader(tr, maxDownload))
		}
	}
}

var releaseVersionRE = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)$`)

// FetchSatmux downloads this program's own linux build for the router, from the GitHub release with the same
// version, and checks it against that release's checksums.txt. A development build has no release.
func FetchSatmux(ctx context.Context, version, goarch string) ([]byte, error) {
	m := releaseVersionRE.FindStringSubmatch(version)
	if m == nil {
		return nil, fmt.Errorf("this is a development build (%q), which has no release to download from; pass --binary with a linux %s build", version, goarch)
	}
	v := m[1]
	archive := fmt.Sprintf("satmux-flight_%s_linux_%s.tar.gz", v, goarch)
	base := fmt.Sprintf("%s/v%s", ReleaseBase, v)
	sums, err := download(ctx, base+"/checksums.txt")
	if err != nil {
		return nil, err
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == archive {
			want = f[0]
		}
	}
	if want == "" {
		return nil, fmt.Errorf("the release's checksums.txt does not list %s", archive)
	}
	tgz, err := download(ctx, base+"/"+archive)
	if err != nil {
		return nil, err
	}
	if got := SHA256(tgz); got != want {
		return nil, fmt.Errorf("%s has SHA-256 %s, but the release lists %s; nothing was copied to the router", archive, got, want)
	}
	return tarMember(tgz, "satmux-flight")
}

// GoArch maps `uname -m` on the router to the architecture name releases use.
func GoArch(machine string) (string, error) {
	switch strings.TrimSpace(machine) {
	case "aarch64", "arm64":
		return "arm64", nil
	case "x86_64":
		return "amd64", nil
	}
	return "", fmt.Errorf("the router's processor is %q; releases are built for aarch64 and x86_64 only, so pass --binary with a build for it", strings.TrimSpace(machine))
}
