package recorder

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// With Recorder.ReadOnly nothing the app does may change real data. Plain writes
// are answered as if they had succeeded and marked as assumed. Everything else is
// refused, by the database itself where it has a read-only mode.

var errReadOnly = errors.New("reqtape: not possible while recording read-only")

var (
	// Asking for a writable transaction gets a read-only one.
	readWrite = regexp.MustCompile(`(?i)\bread\s+write\b`)
	// unlocks finds SQL that would lift the read-only mode or reach past it.
	unlocks = regexp.MustCompile(`(?i)\bset\b[^;]*\w*read_only|\bset_config\s*\([^)]*read_only|\bset\s+(?:@@)?(?:global|persist)|\binto\s+(?:outfile|dumpfile)\b`)
)

// mysqlLocal answers a command that must not reach the server, or returns nil.
func mysqlLocal(c wire.Command, status uint16) (answer []byte, assumed bool) {
	switch {
	case !c.Runs() && c.Op != wire.ComStmtPrepare:
		return nil, false
	case unlocks.Match(c.Query):
		return wire.Error(errReadOnly.Error()), false
	case c.Runs() && tape.CanAssume(c):
		return wire.OK(1, status), true
	}
	return nil, false
}

// harmlessSQL is prepared in place of a write, which MariaDB refuses even to prepare.
// It has as many parameters and no result either.
func harmlessSQL(params int) string {
	return "DO 1" + strings.Repeat(",?", params)
}

func readsRedis(args [][]byte) bool {
	name := resp.Name(args)
	sub := ""
	if len(args) > 1 {
		sub = strings.ToUpper(string(args[1]))
	}
	switch name {
	case "CONFIG":
		return sub == "GET"
	case "CLIENT":
		return sub == "SETINFO" || sub == "SETNAME" || sub == "GETNAME" || sub == "ID" || sub == "INFO"
	case "SCRIPT":
		return sub == "EXISTS"
	case "HELLO", "AUTH", "SELECT", "PING", "ECHO", "INFO", "COMMAND", "READONLY", "READWRITE", "QUIT",
		"GET", "MGET", "STRLEN", "GETRANGE", "EXISTS", "TYPE", "TTL", "PTTL", "EXPIRETIME", "PEXPIRETIME", "KEYS", "SCAN", "DBSIZE", "RANDOMKEY",
		"HGET", "HMGET", "HGETALL", "HEXISTS", "HKEYS", "HVALS", "HLEN", "HSCAN", "HSTRLEN", "HRANDFIELD",
		"LRANGE", "LLEN", "LINDEX", "LPOS", "SMEMBERS", "SISMEMBER", "SMISMEMBER", "SCARD", "SSCAN", "SRANDMEMBER", "SINTER", "SUNION", "SDIFF", "SINTERCARD",
		"ZRANGE", "ZRANGEBYSCORE", "ZRANGEBYLEX", "ZREVRANGE", "ZREVRANGEBYSCORE", "ZSCORE", "ZMSCORE", "ZRANK", "ZREVRANK", "ZCARD", "ZCOUNT", "ZLEXCOUNT", "ZSCAN",
		"GETBIT", "BITCOUNT", "BITPOS", "PFCOUNT", "GEOSEARCH", "GEOPOS", "GEODIST", "GEOHASH", "XRANGE", "XREVRANGE", "XLEN", "XINFO",
		"EVAL_RO", "EVALSHA_RO", "FCALL_RO", "JSON.GET", "JSON.MGET", "TIME", "OBJECT", "MEMORY", "LASTSAVE":
		return true
	}
	return false
}

// redisReadOnly handles one command at a time. Transactions are not passed on: at
// EXEC, their commands are run one by one.
// redisReadOnly runs commands that only read through call. For a cluster, self is
// the address that reqtape presents as its only node.
func (r *Recorder) redisReadOnly(client net.Conn, call func(args [][]byte, raw []byte) ([]byte, error), self string) error {
	cr, cw := bufio.NewReader(client), bufio.NewWriter(client)
	// run returns the reply to a command and whether it was made up.
	run := func(args [][]byte, raw []byte) (reply []byte, assumed bool, err error) {
		if !readsRedis(args) {
			if reply = resp.Assumed(resp.Name(args)); reply == nil {
				reply = []byte("-ERR " + errReadOnly.Error() + "\r\n")
			}
			return reply, true, nil
		}
		reply, err = call(args, raw)
		return reply, false, err
	}
	type queued struct {
		args [][]byte
		raw  []byte
	}
	var queue []queued
	multi := false
	for {
		if cr.Buffered() == 0 {
			if err := cw.Flush(); err != nil {
				return nil
			}
		}
		args, raw, err := resp.ReadCommand(cr)
		if err != nil {
			return nil // the client left
		}
		if len(args) == 0 {
			continue
		}
		if self != "" {
			if reply := resp.ClusterReply(args, self); reply != nil {
				cw.Write(reply)
				continue
			}
		}
		in, name := r.begin(), resp.Name(args)
		var reply []byte
		assumed := false
		switch {
		case name == "MULTI":
			multi, queue, reply = true, nil, []byte("+OK\r\n")
		case name == "WATCH" || name == "UNWATCH":
			reply = []byte("+OK\r\n")
		case name == "DISCARD":
			multi, reply = false, []byte("+OK\r\n")
		case name == "EXEC":
			multi = false
			reply = fmt.Appendf(nil, "*%d\r\n", len(queue))
			for _, q := range queue {
				one, made, err := run(q.args, q.raw)
				if err != nil {
					return err
				}
				reply, assumed = append(reply, one...), assumed || made
			}
		case multi:
			queue, reply = append(queue, queued{args, raw}), []byte("+QUEUED\r\n")
		default:
			if reply, assumed, err = run(args, raw); err != nil {
				return err
			}
		}
		command := resp.Format(args)
		r.add(in, nil, &tape.Event{Op: resp.Op, SQL: string(command), Query: command, Response: [][]byte{reply}, Assumed: assumed}, len(raw)+len(reply))
		if _, err := cw.Write(reply); err != nil {
			return nil
		}
	}
}

// mongoReadOnly returns the command to send in place of m, or the answer to give
// without asking the server.
func mongoReadOnly(m *mongowire.Message, command []byte) (send *mongowire.Message, answer []byte, err error) {
	name := m.Name()
	ok := mongowire.Double("ok", 1)
	refuse := mongowire.Document(mongowire.Double("ok", 0), mongowire.String("errmsg", errReadOnly.Error()), mongowire.Int("code", 20))
	switch name {
	case "insert", "update", "delete":
		return nil, mongowire.Document(mongowire.Int("n", 1), mongowire.Int("nModified", 1), ok), nil
	case "commitTransaction", "abortTransaction":
		return nil, mongowire.Document(ok), nil
	case "aggregate":
		if bytes.Contains(command, []byte(`"$out"`)) || bytes.Contains(command, []byte(`"$merge"`)) {
			return nil, refuse, nil
		}
	case "find", "count", "distinct", "getMore", "killCursors", "listCollections", "listIndexes", "listDatabases",
		"ping", "buildInfo", "buildinfo", "endSessions", "refreshSessions", "connectionStatus", "dbStats", "collStats",
		"getParameter", "explain":
	default:
		if mongowire.Handshake(name) || mongowire.Login(name) {
			return m, nil, nil
		}
		return nil, refuse, nil
	}
	// The transaction may have begun with a write that was never sent.
	send, err = m.Outside()
	return send, nil, err
}
