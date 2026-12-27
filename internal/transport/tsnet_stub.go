//go:build !tsnet

package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

var errTSNetNotBuilt = errors.New("embedded Tailscale (tsnet) is not compiled into this binary; rebuild with `make build-full` (`go build -tags tsnet ./cmd/fleet`)")

// TSNetBuilt reports whether this binary includes embedded Tailscale (tsnet).
const TSNetBuilt = false

// TSNet is a stub transport when compiled without `-tags tsnet`.
type TSNet struct {
	httpDelegate
}

// NewTSNet creates the embedded tsnet client transport stub.
func NewTSNet(config.TSNetConfig, string) *TSNet {
	return &TSNet{
		httpDelegate: httpDelegate{
			resolve: func(context.Context, fleet.Node) (*LAN, fleet.Node, error) {
				return nil, fleet.Node{}, errTSNetNotBuilt
			},
		},
	}
}

func (t *TSNet) Name() string { return "tsnet" }
func (t *TSNet) Close() error { return nil }
func (t *TSNet) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errTSNetNotBuilt
}
func (t *TSNet) TunnelEndpoint(context.Context, fleet.Node) (fleet.Node, func(context.Context, string, string) (net.Conn, error), error) {
	return fleet.Node{}, nil, errTSNetNotBuilt
}
func (t *TSNet) Login(context.Context, io.Writer) (string, error) {
	return "", errTSNetNotBuilt
}

// TSNetStatusFunc queries the live status of an embedded tsnet listener.
type TSNetStatusFunc func(ctx context.Context) fleet.TSNetStatus

// StartTSNetListener returns a helpful error when compiled without `-tags tsnet`.
func StartTSNetListener(context.Context, config.TSNetConfig, string, io.Writer) (net.Listener, *http.Client, TSNetStatusFunc, func() error, error) {
	return nil, nil, nil, nil, errTSNetNotBuilt
}
