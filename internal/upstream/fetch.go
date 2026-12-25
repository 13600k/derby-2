package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Fetcher downloads files that prompts link to. An agent, or a page it read,
// chose the address, so only public ones are allowed.
type Fetcher struct {
	http  *http.Client
	allow func(netip.AddrPort) error
}

var errPrivate = errors.New("the address is not public")

var blocked = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/127", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func publicOnly(a netip.AddrPort) error {
	ip := a.Addr().Unmap().WithZone("")
	for _, p := range blocked {
		if p.Contains(ip) {
			return errPrivate
		}
	}
	if a.Port() != 80 && a.Port() != 443 {
		return errors.New("only ports 80 and 443 are allowed")
	}
	return nil
}

func NewFetcher() *Fetcher {
	f := &Fetcher{allow: publicOnly}
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, addr string, _ syscall.RawConn) error {
		// This runs on the resolved address right before connecting, so a name
		// that changes its answer after a check gains nothing.
		a, err := netip.ParseAddrPort(addr)
		if err != nil {
			return err
		}
		return f.allow(a)
	}}
	f.http = &http.Client{
		// No proxy: it would do the connecting, and the check with it.
		Transport: &http.Transport{DialContext: d.DialContext, DisableCompression: true, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 20 * time.Second, MaxIdleConns: 10, IdleConnTimeout: 10 * time.Second},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			return checkURL(req.URL)
		},
	}
	return f
}

func checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("only http and https links are allowed")
	}
	if u.User != nil {
		return errors.New("links with a user name are not allowed")
	}
	return nil
}

// Open begins to download a file.
func (f *Fetcher) Open(ctx context.Context, link string) (*http.Response, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, errors.New("the link is not valid")
	}
	if err := checkURL(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, errors.New("the link is not valid")
	}
	req.Header.Set("User-Agent", "derby2")
	res, err := f.http.Do(req)
	if err != nil {
		if errors.Is(err, errPrivate) {
			return nil, errPrivate
		}
		var ue *url.Error
		if errors.As(err, &ue) && !errors.As(ue.Err, new(*net.OpError)) {
			return nil, ue.Err
		}
		return nil, errors.New("the server could not be reached")
	}
	if res.StatusCode != 200 {
		_ = res.Body.Close()
		return nil, fmt.Errorf("the server answered %d", res.StatusCode)
	}
	return res, nil
}

// Fetch downloads a file of at most max bytes and returns its type.
func (f *Fetcher) Fetch(ctx context.Context, link string, max int64) (string, []byte, error) {
	most := 20 * time.Second
	if max > 50<<20 { // a video
		most = 2 * time.Minute
	}
	ctx, stop := context.WithTimeout(ctx, most)
	defer stop()
	res, err := f.Open(ctx, link)
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return "", nil, errors.New("the download broke off")
	}
	if int64(len(data)) > max {
		return "", nil, fmt.Errorf("the file is larger than %d MB", max>>20)
	}
	if len(data) == 0 {
		return "", nil, errors.New("the file is empty")
	}
	kind, _, _ := strings.Cut(http.DetectContentType(data), ";")
	if given, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";"); kind == "application/octet-stream" || strings.HasPrefix(kind, "text/") {
		if given = strings.ToLower(strings.TrimSpace(given)); given != "" {
			kind = given // sniffing does not know every audio type
		}
	}
	for _, ok := range []string{"image/", "audio/", "video/", "text/plain", "application/pdf"} {
		if strings.HasPrefix(kind, ok) {
			return kind, data, nil
		}
	}
	return "", nil, fmt.Errorf("files of type %s are not allowed", kind)
}
