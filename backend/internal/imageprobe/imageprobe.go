// Package imageprobe reads a cloud image's virtual disk size from its URL without downloading it.
package imageprobe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrUnknownFormat is returned when the image is not qcow2, so its virtual size cannot be read from a header.
// Raw and compressed images fall here.
var ErrUnknownFormat = errors.New("image is not qcow2")

// ErrUnreachable is returned when the image URL cannot be fetched: a network error or an HTTP error status.
var ErrUnreachable = errors.New("image url cannot be fetched")

// ErrBlocked is returned when the image URL leads to an address images may not come from.
var ErrBlocked = errors.New("image url leads to an internal address")

// qcow2 header: magic "QFI\xfb" at offset 0, big-endian virtual size in bytes at offset 24.
const qcow2HeaderLen = 32

var qcow2Magic = []byte{'Q', 'F', 'I', 0xfb}

// internal is what neither netip.Addr.IsPrivate nor IsGlobalUnicast tells apart from public addresses.
var internal = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared, such as kube-ovn's join subnet
	netip.MustParsePrefix("198.18.0.0/15"), // the VPCs' DNS servers
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64: an IPv4 address inside
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

type Prober struct {
	client            *http.Client
	reserved, allowed []netip.Prefix
}

// New returns a prober that connects only to public addresses outside reserved, and to allowed ones.
func New(reserved, allowed []netip.Prefix) *Prober {
	p := &Prober{reserved: reserved, allowed: allowed}
	// Checked on every connection with the address it goes to, so neither a name that resolves to an internal
	// address nor a redirect gets around it.
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		to, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if !p.mayReach(to.Addr()) {
			return fmt.Errorf("%w: %s", ErrBlocked, to.Addr())
		}
		return nil
	}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	transport.Proxy = nil // the check would see the proxy's address only
	p.client = &http.Client{Timeout: 15 * time.Second, Transport: transport}
	return p
}

func (p *Prober) mayReach(address netip.Addr) bool {
	address = address.Unmap().WithZone("")
	in := func(prefixes []netip.Prefix) bool {
		return slices.ContainsFunc(prefixes, func(prefix netip.Prefix) bool { return prefix.Contains(address) })
	}
	if in(p.allowed) {
		return true
	}
	return address.IsGlobalUnicast() && !address.IsPrivate() && !in(internal) && !in(p.reserved)
}

// VirtualSize fetches the first bytes of the image with a range request and returns the qcow2 virtual size.
func (p *Prober) VirtualSize(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", qcow2HeaderLen-1))
	resp, err := p.client.Do(req)
	if errors.Is(err, ErrBlocked) {
		return 0, err
	}
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("%w: %s", ErrUnreachable, resp.Status)
	}
	// A server that ignores Range sends the whole file; only the header is read before closing.
	header := make([]byte, qcow2HeaderLen)
	if _, err := io.ReadFull(resp.Body, header); err != nil {
		return 0, ErrUnknownFormat
	}
	if size, ok := qcow2Size(header); ok {
		if binary.BigEndian.Uint64(header[8:16]) != 0 {
			return 0, ErrUnknownFormat // a backing file, which the importer would open
		}
		return size, nil
	}
	// Not qcow2: a raw disk or an ISO image is as large as its file. A compressed file or another disk format
	// is only sized once CDI has converted it.
	if _, err := ReadHeader(header, 0); err != nil {
		return 0, ErrUnknownFormat
	}
	if total := fileLength(resp); total > 0 {
		return total, nil
	}
	return 0, ErrUnknownFormat
}

// fileLength is the whole file's length from an answer to a range request: the total in Content-Range, or the
// length of a server that sent the whole file. It is 0 when the server does not say.
func fileLength(resp *http.Response) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		_, total, found := strings.Cut(resp.Header.Get("Content-Range"), "/")
		if !found {
			return 0
		}
		n, err := strconv.ParseInt(total, 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	return max(resp.ContentLength, 0)
}
