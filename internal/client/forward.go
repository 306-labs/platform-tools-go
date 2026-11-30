package client

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

func (c *Client) hostPrefix() string {
	if c.Serial != "" {
		return "host-serial:" + c.Serial + ":"
	}
	return "host:"
}

// twoStatus runs a host request that answers OKAY to accept it and then a
// second status with the outcome. The connection is returned for any payload.
func (c *Client) twoStatus(req string, timeout time.Duration) (net.Conn, error) {
	conn, err := c.dial(req)
	if err != nil {
		return nil, err
	}
	if timeout > 0 {
		conn.SetDeadline(time.Now().Add(timeout))
	}
	if err := readStatus(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// WaitFor blocks until the selected device is in state: device, recovery,
// sideload, rescue, bootloader, any (online in any mode) or disconnect.
// A zero timeout waits forever.
func (c *Client) WaitFor(state string, timeout time.Duration) error {
	conn, err := c.twoStatus(c.hostPrefix()+"wait-for-any-"+state, timeout)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fmt.Errorf("timed out waiting for %s", state)
		}
		return err
	}
	return conn.Close()
}

type Forward struct {
	Serial string `json:"serial"`
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

// Forward makes the host listen on local and carry connections to remote on
// the device. With local "tcp:0" it returns the port the system picked.
func (c *Client) Forward(local, remote string, noRebind bool) (port string, err error) {
	req := "forward:"
	if noRebind {
		req += "norebind:"
	}
	conn, err := c.twoStatus(c.hostPrefix()+req+local+";"+remote, 0)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if local == "tcp:0" {
		return readLP(conn)
	}
	return "", nil
}

// RemoveForward removes one host listener, or all of them when local is empty.
func (c *Client) RemoveForward(local string) error {
	req := "killforward-all"
	if local != "" {
		req = "killforward:" + local
	}
	conn, err := c.twoStatus(c.hostPrefix()+req, 0)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (c *Client) Forwards() ([]Forward, error) {
	out, err := c.Query("host:list-forward")
	if err != nil {
		return nil, err
	}
	return parseForwards(out), nil
}

func parseForwards(out string) []Forward {
	list := []Forward{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			list = append(list, Forward{f[0], f[1], f[2]})
		}
	}
	return list
}

// reverseRequest sends a reverse: request to adbd, which answers in-stream.
func (c *Client) reverseRequest(req string) (net.Conn, error) {
	conn, err := c.Open("reverse:" + req)
	if err != nil {
		return nil, err
	}
	if err := readStatus(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Reverse makes the device listen on remote and carry connections to local on
// the host. With remote "tcp:0" it returns the port the device picked.
func (c *Client) Reverse(remote, local string, noRebind bool) (port string, err error) {
	req := "forward:"
	if noRebind {
		req += "norebind:"
	}
	conn, err := c.reverseRequest(req + remote + ";" + local)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if remote == "tcp:0" {
		return readLP(conn)
	}
	return "", nil
}

// RemoveReverse removes one device listener, or all of them when remote is empty.
func (c *Client) RemoveReverse(remote string) error {
	req := "killforward-all"
	if remote != "" {
		req = "killforward:" + remote
	}
	conn, err := c.reverseRequest(req)
	if err != nil {
		return err
	}
	return conn.Close()
}

// Reverses lists device listeners. Serial holds adbd's transport name, and
// Local/Remote keep their meaning: Remote is the device side.
func (c *Client) Reverses() ([]Forward, error) {
	// Unlike the other reverse requests, adbd answers this one without a status.
	conn, err := c.Open("reverse:list-forward")
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	out, err := readLP(conn)
	if err != nil {
		return nil, err
	}
	list := []Forward{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			list = append(list, Forward{Serial: f[0], Remote: f[1], Local: f[2]})
		}
	}
	return list, nil
}
