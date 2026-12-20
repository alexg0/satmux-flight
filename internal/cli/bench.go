package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
)

// BenchCmd times a few URLs direct and through the client.
type BenchCmd struct {
	URL  []string `help:"URL to time; repeat for several." default:"https://example.com/,https://pypi.org/simple/requests/,https://en.wikipedia.org/wiki/Satellite"`
	Runs int      `help:"Fetches per URL and path; the median is shown." default:"3"`
}

// Run prints medians. Direct fetches ignore any system proxy so the two columns are really different paths.
func (b *BenchCmd) Run(a *App) error {
	if b.Runs < 1 || b.Runs > 20 {
		return usageErr("--runs must be between 1 and 20")
	}
	for _, u := range b.URL {
		if p, err := url.Parse(u); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return usageErr("--url %q must be an http or https address", u)
		}
	}
	cfg, err := a.loadActive(nil)
	if err != nil {
		return err
	}
	if _, verified, err := ownedStatus(cfg); err != nil {
		return backend.Errf(backend.ExitClient, "run `satmux-flight up` first", "the client is not running on %s: %v", httpAddr(cfg), err)
	} else if !verified {
		return backend.Errf(backend.ExitClient, "install lsof, then run bench again", "not measuring: %s, so a page fetched through %s may not travel through the relay", unverifiedNote, httpAddr(cfg))
	}
	px, _ := url.Parse("http://" + httpAddr(cfg))
	direct := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: nil}}
	via := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px)}}
	fmt.Fprintf(a.Out, "%-52s %10s %10s\n", "URL", "direct", "satmux")
	for _, u := range b.URL {
		fmt.Fprintf(a.Out, "%-52s %10s %10s\n", u, median(direct, u, b.Runs), median(via, u, b.Runs))
	}
	return nil
}

func median(c *http.Client, u string, n int) string {
	var ds []time.Duration
	for i := 0; i < n; i++ {
		t0 := time.Now()
		resp, err := c.Get(u)
		if err != nil {
			return "error"
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		ds = append(ds, time.Since(t0))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	return fmt.Sprintf("%.2fs", ds[len(ds)/2].Seconds())
}
