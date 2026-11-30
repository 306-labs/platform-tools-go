// Package client talks to an adb host server (ours or stock) over the smart-socket protocol.
package client

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
)

type Client struct {
	Addr   string
	Serial string
}

type DeviceInfo struct {
	Serial      string `json:"serial"`
	State       string `json:"state"`
	Model       string `json:"model,omitempty"`
	Product     string `json:"product,omitempty"`
	Device      string `json:"device,omitempty"`
	TransportID string `json:"transport_id,omitempty"`
}

func readStatus(r io.Reader) error {
	var st [4]byte
	if _, err := io.ReadFull(r, st[:]); err != nil {
		return fmt.Errorf("reading server response: %w", err)
	}
	switch string(st[:]) {
	case "OKAY":
		return nil
	case "FAIL":
		msg, err := readLP(r)
		if err != nil {
			return err
		}
		return errors.New(msg)
	}
	return fmt.Errorf("unexpected server response %q", st[:])
}

func readLP(r io.Reader) (string, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(l[:]), 16, 16)
	if err != nil {
		return "", fmt.Errorf("malformed length %q from server", l[:])
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func send(c net.Conn, req string) error {
	if _, err := fmt.Fprintf(c, "%04x%s", len(req), req); err != nil {
		return err
	}
	return readStatus(c)
}

func (c *Client) dial(req string) (net.Conn, error) {
	conn, err := net.Dial("tcp", c.Addr)
	if err != nil {
		return nil, err
	}
	if err := send(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Query runs a host request that answers with one length-prefixed string.
func (c *Client) Query(req string) (string, error) {
	conn, err := c.dial(req)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return readLP(conn)
}

func (c *Client) deviceQuery(cmd string) (string, error) {
	if c.Serial != "" {
		return c.Query("host-serial:" + c.Serial + ":" + cmd)
	}
	return c.Query("host:" + cmd)
}

// Open starts a service on the selected device.
func (c *Client) Open(service string) (net.Conn, error) {
	req := "host:transport-any"
	if c.Serial != "" {
		req = "host:transport:" + c.Serial
	}
	conn, err := c.dial(req)
	if err != nil {
		return nil, err
	}
	if err := send(conn, service); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *Client) ServerVersion() (int, error) {
	v, err := c.Query("host:version")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(v, 16, 32)
	return int(n), err
}

func (c *Client) Kill() error {
	conn, err := c.dial("host:kill")
	if err != nil {
		return err
	}
	return conn.Close()
}

func (c *Client) Connect(addr string) (string, error) { return c.Query("host:connect:" + addr) }

func (c *Client) Disconnect(addr string) (string, error) { return c.Query("host:disconnect:" + addr) }

func (c *Client) Devices() ([]DeviceInfo, error) {
	out, err := c.Query("host:devices-l")
	if err != nil {
		return nil, err
	}
	devs := []DeviceInfo{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		d := DeviceInfo{Serial: f[0], State: f[1]}
		for _, kv := range f[2:] {
			k, v, _ := strings.Cut(kv, ":")
			switch k {
			case "model":
				d.Model = v
			case "product":
				d.Product = v
			case "device":
				d.Device = v
			case "transport_id":
				d.TransportID = v
			}
		}
		devs = append(devs, d)
	}
	return devs, nil
}

func (c *Client) Features() (map[string]bool, error) {
	out, err := c.deviceQuery("features")
	if err != nil {
		return nil, err
	}
	feats := map[string]bool{}
	for _, f := range strings.Split(out, ",") {
		if f != "" {
			feats[f] = true
		}
	}
	return feats, nil
}
