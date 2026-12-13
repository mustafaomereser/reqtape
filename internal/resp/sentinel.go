package resp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
)

// ServeSentinel is a Redis Sentinel that names master as the master, whatever
// name the client asks for. Apps configured for Sentinel are given its address,
// and so reach reqtape's own Redis.
func ServeSentinel(l net.Listener, master string) error {
	host, port, err := net.SplitHostPort(master)
	if err != nil {
		return err
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			sentinel(conn, host, port)
		}()
	}
}

func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }

func array(items ...string) string {
	return "*" + strconv.Itoa(len(items)) + "\r\n" + strings.Join(items, "")
}

func sentinel(conn net.Conn, host, port string) {
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	describe := func(name string) string {
		return array(bulk("name"), bulk(name), bulk("ip"), bulk(host), bulk("port"), bulk(port), bulk("flags"), bulk("master"),
			bulk("num-slaves"), bulk("0"), bulk("num-other-sentinels"), bulk("0"), bulk("quorum"), bulk("1"))
	}
	for {
		args, _, err := ReadCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		arg := func(i int) string {
			if i < len(args) {
				return string(args[i])
			}
			return "mymaster"
		}
		var reply string
		switch Name(args) {
		case "PING":
			reply = "+PONG\r\n"
		case "AUTH", "CLIENT", "SELECT", "READONLY", "QUIT":
			reply = "+OK\r\n"
		case "HELLO":
			if arg(1) == "3" {
				reply = "-NOPROTO reqtape's Sentinel speaks RESP2 only\r\n"
			} else {
				reply = array(bulk("server"), bulk("redis"), bulk("version"), bulk("7.0.0"), bulk("proto"), ":2\r\n",
					bulk("id"), ":1\r\n", bulk("mode"), bulk("sentinel"), bulk("role"), bulk("sentinel"), bulk("modules"), "*0\r\n")
			}
		case "ROLE":
			reply = array(bulk("sentinel"), "*0\r\n")
		case "INFO":
			reply = bulk("# Server\r\nredis_mode:sentinel\r\n# Sentinel\r\nsentinel_masters:1\r\n")
		case "SUBSCRIBE", "PSUBSCRIBE": // news of failovers, which never come
			for i, ch := range args[1:] {
				reply += array(bulk(strings.ToLower(Name(args))), bulk(string(ch)), ":"+strconv.Itoa(i+1)+"\r\n")
			}
		case "SENTINEL":
			switch strings.ToLower(arg(1)) {
			case "get-master-addr-by-name":
				reply = array(bulk(host), bulk(port))
			case "master":
				reply = describe(arg(2))
			case "masters":
				reply = array(describe("mymaster"))
			case "sentinels", "slaves", "replicas":
				reply = "*0\r\n"
			default:
				reply = "-ERR reqtape's Sentinel does not know SENTINEL " + strings.ToUpper(arg(1)) + "\r\n"
			}
		default:
			reply = "-ERR unknown command '" + Name(args) + "' for reqtape's Sentinel\r\n"
		}
		w.WriteString(reply)
		if r.Buffered() == 0 && w.Flush() != nil {
			return
		}
	}
}

// AskSentinel asks a real Sentinel where the master called name is.
func AskSentinel(conn io.ReadWriter, name string) (string, error) {
	if _, err := io.WriteString(conn, array(bulk("SENTINEL"), bulk("get-master-addr-by-name"), bulk(name))); err != nil {
		return "", err
	}
	// The answer has the form of a command: an array of strings.
	answer, _, err := ReadCommand(bufio.NewReader(conn))
	if err != nil {
		return "", err
	}
	if len(answer) != 2 {
		if len(answer) > 0 && strings.HasPrefix(string(answer[0]), "-") {
			return "", errors.New(strings.TrimPrefix(string(answer[0]), "-") + " (from the Sentinel)")
		}
		return "", fmt.Errorf("the Sentinel does not know a master called %q", name)
	}
	return net.JoinHostPort(string(answer[0]), string(answer[1])), nil
}
