package wire

import (
	"encoding/binary"
	"slices"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
)

// Command is a client command without its connection-specific statement ID. Op is
// a MySQL command, a PostgreSQL message type or the constant of another database.
type Command struct {
	Op     byte
	Query  []byte // SQL; for statement commands, the prepared SQL
	Args   []byte // execute payload, always including the parameter types
	Long   []byte // parameter data sent ahead with COM_STMT_SEND_LONG_DATA
	Params int    // number of parameters in Args
	Stmt   *Stmt  // set for statement commands when known
}

// Runs reports whether the command executes SQL.
func (c Command) Runs() bool {
	switch c.Op {
	case ComQuery, ComStmtExecute, pgwire.Query, pgwire.Execute, resp.Op, mongowire.Op:
		return true
	}
	return false
}

// Stmt is a prepared statement.
type Stmt struct {
	Query    []byte
	Response [][]byte // prepare response
	long     []byte
	types    []byte // parameter types of the last execution
}

// Session tracks the prepared statements of one connection.
type Session struct{ stmts map[uint32]*Stmt }

func NewSession() *Session { return &Session{stmts: map[uint32]*Stmt{}} }

// Decode parses a raw command.
func (s *Session) Decode(p []byte) Command {
	c := Command{Op: p[0]}
	switch c.Op {
	case ComStmtExecute, ComStmtLongData, ComStmtClose, ComStmtReset, ComStmtFetch:
		if len(p) < 5 {
			return c
		}
		id := binary.LittleEndian.Uint32(p[1:])
		st := s.stmts[id]
		if st == nil {
			c.Args = p[5:]
			return c
		}
		c.Query, c.Stmt = st.Query, st
		switch c.Op {
		case ComStmtLongData:
			st.long = append(st.long, p[5:]...)
		case ComStmtExecute:
			c.Args, c.Params = st.execute(p[5:])
			c.Long, st.long = st.long, nil
		case ComStmtReset:
			st.long = nil
		case ComStmtClose:
			delete(s.stmts, id)
		default:
			c.Args = p[5:]
		}
	default:
		c.Query = p[1:]
	}
	return c
}

// execute adds the parameter types to a payload. Drivers may send them only the
// first time, which would make equal executions look different.
func (s *Stmt) execute(p []byte) ([]byte, int) {
	if len(s.Response[0]) < 9 {
		return p, 0
	}
	n := int(binary.LittleEndian.Uint16(s.Response[0][7:]))
	flag := 5 + (n+7)/8 // cursor flags, iteration count, NULL bitmap
	if n == 0 || len(p) <= flag {
		return p, n
	}
	if p[flag] == 1 {
		if len(p) >= flag+1+2*n {
			s.types = slices.Clone(p[flag+1 : flag+1+2*n])
		}
		return p, n
	}
	return slices.Concat(p[:flag], []byte{1}, s.types, p[flag+1:]), n
}

// Prepared registers the statement of a successful prepare response.
func (s *Session) Prepared(query []byte, response [][]byte) {
	if len(response) > 0 && len(response[0]) >= 5 && response[0][0] == 0 {
		s.stmts[binary.LittleEndian.Uint32(response[0][1:])] = &Stmt{Query: query, Response: response}
	}
}
