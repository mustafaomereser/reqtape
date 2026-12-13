package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Slots is the number of hash slots in Redis Cluster.
const Slots = 16384

// Slot returns the hash slot of a key, honoring {hash tags}.
func Slot(key []byte) int {
	if start := bytes.IndexByte(key, '{'); start >= 0 {
		if end := bytes.IndexByte(key[start+1:], '}'); end > 0 {
			key = key[start+1 : start+1+end]
		}
	}
	var crc uint16 // CRC16/XMODEM
	for _, b := range key {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return int(crc) % Slots
}

// KeyIndex returns the position of the first key of a command, or -1 for
// commands without keys, which any node can answer.
func KeyIndex(args [][]byte) int {
	numkeys := func(at int) int { // keys follow a count
		if at < len(args) {
			if n, err := strconv.Atoi(string(args[at])); err == nil && n > 0 && at+1 < len(args) {
				return at + 1
			}
		}
		return -1
	}
	switch Name(args) {
	case "PING", "ECHO", "AUTH", "HELLO", "SELECT", "CLIENT", "INFO", "COMMAND", "CONFIG", "TIME", "DBSIZE", "FLUSHDB",
		"FLUSHALL", "SCRIPT", "FUNCTION", "KEYS", "SCAN", "RANDOMKEY", "MULTI", "EXEC", "DISCARD", "UNWATCH", "QUIT", "RESET",
		"WAIT", "LASTSAVE", "PUBLISH", "PUBSUB", "SLOWLOG", "LATENCY", "ROLE", "CLUSTER", "READONLY", "READWRITE", "ASKING":
		return -1
	case "EVAL", "EVALSHA", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO":
		return numkeys(2)
	case "LMPOP", "ZMPOP", "SINTERCARD", "ZINTERCARD", "ZINTER", "ZUNION", "ZDIFF":
		return numkeys(1)
	case "BLMPOP", "BZMPOP":
		return numkeys(2)
	case "BITOP", "OBJECT", "MEMORY", "XINFO":
		if len(args) > 2 {
			return 2
		}
		return -1
	case "XREAD", "XREADGROUP":
		for i, a := range args {
			if strings.EqualFold(string(a), "STREAMS") && i+1 < len(args) {
				return i + 1
			}
		}
		return -1
	}
	if len(args) > 1 {
		return 1
	}
	return -1
}

// clusterID names reqtape's single node.
const clusterID = "7265717461706500000000000000000000000000"

// ClusterReply answers the commands with which a client learns the layout of a
// cluster: reqtape presents itself, at self, as its only node. It returns nil
// for other commands.
func ClusterReply(args [][]byte, self string) []byte {
	host, port, _ := net.SplitHostPort(self)
	p, _ := strconv.Atoi(port)
	switch Name(args) {
	case "READONLY", "READWRITE", "ASKING":
		return []byte("+OK\r\n")
	case "CLUSTER":
	default:
		return nil
	}
	sub := ""
	if len(args) > 1 {
		sub = strings.ToUpper(string(args[1]))
	}
	switch sub {
	case "SLOTS":
		return []byte(array(array(":0\r\n", ":"+strconv.Itoa(Slots-1)+"\r\n", array(bulk(host), ":"+port+"\r\n", bulk(clusterID)))))
	case "SHARDS":
		node := array(bulk("id"), bulk(clusterID), bulk("port"), ":"+port+"\r\n", bulk("ip"), bulk(host), bulk("endpoint"), bulk(host),
			bulk("role"), bulk("master"), bulk("replication-offset"), ":0\r\n", bulk("health"), bulk("online"))
		return []byte(array(array(bulk("slots"), array(":0\r\n", ":"+strconv.Itoa(Slots-1)+"\r\n"), bulk("nodes"), array(node))))
	case "NODES":
		return []byte(bulk(fmt.Sprintf("%s %s:%d@%d myself,master - 0 0 1 connected 0-%d\n", clusterID, host, p, p+10000, Slots-1)))
	case "MYID":
		return []byte(bulk(clusterID))
	case "INFO":
		return []byte(bulk("cluster_enabled:1\r\ncluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_known_nodes:1\r\ncluster_size:1\r\ncluster_current_epoch:1\r\ncluster_my_epoch:1\r\n"))
	case "KEYSLOT":
		if len(args) > 2 {
			return []byte(":" + strconv.Itoa(Slot(args[2])) + "\r\n")
		}
	}
	return []byte("-ERR reqtape does not support CLUSTER " + sub + "\r\n")
}

// SlotRange is a range of slots and the address of the master that holds them.
type SlotRange struct {
	First, Last int
	Addr        string
}

// ParseSlots reads a reply to CLUSTER SLOTS. A node listed without a host is
// at fallback, the host that was asked.
func ParseSlots(reply []byte, fallback string) ([]SlotRange, error) {
	v, err := parse(bufio.NewReader(bytes.NewReader(reply)), 0)
	if err != nil {
		return nil, err
	}
	if e, ok := v.(error); ok {
		return nil, e
	}
	list, _ := v.([]any)
	var out []SlotRange
	for _, item := range list {
		entry, _ := item.([]any)
		if len(entry) < 3 {
			return nil, errors.New("unexpected CLUSTER SLOTS reply")
		}
		first, ok1 := entry[0].(int64)
		last, ok2 := entry[1].(int64)
		master, _ := entry[2].([]any)
		if !ok1 || !ok2 || len(master) < 2 {
			return nil, errors.New("unexpected CLUSTER SLOTS reply")
		}
		host, _ := master[0].(string)
		port, _ := master[1].(int64)
		if host == "" || host == "?" {
			host = fallback
		}
		out = append(out, SlotRange{int(first), int(last), net.JoinHostPort(host, strconv.FormatInt(port, 10))})
	}
	return out, nil
}

// parse decodes a reply into strings, int64s, errors, nil and []any.
func parse(r *bufio.Reader, depth int) (any, error) {
	line, _, err := readLine(r, nil)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 || depth > maxDepth {
		return nil, errProtocol
	}
	body := string(line[1:])
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return errors.New(body), nil
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '_':
		return nil, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n > maxBulk {
			return nil, errProtocol
		}
		if n < 0 {
			return nil, nil
		}
		v, _, err := readBulk(r, nil, n)
		return string(v), err
	case '*', '%', '>', '~':
		n, err := strconv.Atoi(body)
		if err != nil || n > maxItems {
			return nil, errProtocol
		}
		if line[0] == '%' {
			n *= 2
		}
		var out []any
		for range max(n, 0) {
			v, err := parse(r, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, errProtocol
}
