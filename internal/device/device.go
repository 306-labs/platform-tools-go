// Package device performs the host side of the ADB connection handshake.
package device

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	"github.com/306-labs/platform-tools-go/internal/auth"
	"github.com/306-labs/platform-tools-go/internal/wire"
)

// HostFeatures only lists features negotiated between client and adbd services.
// delayed_ack is left out on purpose: it changes OKAY/WRTE at the packet layer.
var HostFeatures = []string{
	"shell_v2", "cmd", "stat_v2", "ls_v2", "fixed_push_mkdir", "apex", "abb",
	"fixed_push_symlink_timestamp", "abb_exec", "remount_shell", "track_app",
	"sendrecv_v2", "sendrecv_v2_brotli", "sendrecv_v2_lz4", "sendrecv_v2_zstd",
	"sendrecv_v2_dry_run_send",
}

type Options struct {
	Keys []*auth.Key
	// Called once the device has been sent our public key and is waiting for the user.
	OnUnauthorized func()
	// Accept serves streams the device opens towards the host. Nil refuses them all.
	Accept wire.Acceptor
}

type Conn struct {
	*wire.Mux
	// State is the banner's connection type: device, recovery, sideload, rescue.
	State    string
	Props    map[string]string
	Features []string
}

// Handshake blocks until the device accepts the connection, which may mean
// waiting for the user to approve the key. Close t to abort.
func Handshake(t wire.Transport, o Options) (*Conn, error) {
	banner := "host::features=" + strings.Join(HostFeatures, ",")
	if err := t.WritePacket(wire.Packet{Cmd: wire.CmdCNXN, Arg0: wire.Version, Arg1: wire.MaxPayload, Data: []byte(banner)}); err != nil {
		return nil, err
	}
	keys := o.Keys
	sentPub, overTLS := false, false
	for {
		p, err := t.ReadPacket()
		if err != nil {
			// With TLS 1.3 a refused client certificate only shows up here.
			if overTLS {
				return nil, fmt.Errorf("%w (%v)", ErrTLSRejected, err)
			}
			return nil, err
		}
		switch p.Cmd {
		case wire.CmdCNXN:
			c := parseBanner(string(p.Data))
			c.Mux = wire.NewMux(t, int(min(p.Arg1, wire.MaxPayload)), o.Accept)
			return c, nil
		case wire.CmdSTLS:
			if err := startTLS(t, o.Keys); err != nil {
				return nil, err
			}
			overTLS = true
		case wire.CmdAUTH:
			if p.Arg0 != wire.AuthToken {
				continue
			}
			var reply wire.Packet
			switch {
			case len(keys) > 0:
				sig, err := keys[0].Sign(p.Data)
				if err != nil {
					return nil, fmt.Errorf("signing auth token: %w", err)
				}
				keys = keys[1:]
				reply = wire.Packet{Cmd: wire.CmdAUTH, Arg0: wire.AuthSignature, Data: sig}
			case !sentPub && len(o.Keys) > 0:
				sentPub = true
				reply = wire.Packet{Cmd: wire.CmdAUTH, Arg0: wire.AuthPublicKey, Data: append(o.Keys[0].PublicKey(), 0)}
			case !sentPub:
				return nil, errors.New("device requires authentication but no key is loaded")
			default:
				continue
			}
			if err := t.WritePacket(reply); err != nil {
				return nil, err
			}
			if sentPub && o.OnUnauthorized != nil {
				o.OnUnauthorized()
			}
		}
	}
}

// ErrTLSRejected means the device dropped the TLS connection, which is what
// adbd does when it does not know this host's key.
var ErrTLSRejected = errors.New("the device does not know this computer's key over wireless debugging; pair first, or authorize it once over USB")

// startTLS answers the device's STLS and moves the connection to TLS. adbd
// then identifies the host by its certificate's key instead of AUTH packets.
func startTLS(t wire.Transport, keys []*auth.Key) error {
	up, ok := t.(wire.TLSUpgrader)
	if !ok {
		return errors.New("device asked for TLS on a connection that cannot carry it")
	}
	if len(keys) == 0 {
		return errors.New("device requires TLS but no key is loaded")
	}
	cert, err := keys[0].Certificate()
	if err != nil {
		return err
	}
	if err := t.WritePacket(wire.Packet{Cmd: wire.CmdSTLS, Arg0: wire.TLSVersion}); err != nil {
		return err
	}
	_, err = up.UpgradeTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		// The device's certificate is self-signed and adb has never
		// authenticated devices, so there is nothing to verify it against.
		InsecureSkipVerify: true,
	}, false)
	if err != nil {
		return fmt.Errorf("%w (%v)", ErrTLSRejected, err)
	}
	return nil
}

// parseBanner reads "device::ro.product.name=x;ro.product.model=y;features=a,b".
func parseBanner(b string) *Conn {
	c := &Conn{Props: map[string]string{}}
	parts := strings.SplitN(strings.TrimRight(b, "\x00"), ":", 3)
	c.State = parts[0]
	if len(parts) < 3 {
		return c
	}
	for _, kv := range strings.Split(parts[2], ";") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if k == "features" {
			c.Features = strings.Split(v, ",")
		} else {
			c.Props[k] = v
		}
	}
	return c
}
