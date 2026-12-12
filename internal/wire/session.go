package wire

import "encoding/binary"

// Command is a client command without its connection-specific statement ID.
type Command struct {
	Op    byte
	Query []byte // SQL; for statement commands, the prepared SQL
	Args  []byte // raw bound parameters
	Stmt  *Stmt  // set for statement commands when known
}

// Stmt is a prepared statement.
type Stmt struct {
	Query    []byte
	Response [][]byte // prepare response
	long     []byte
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
			c.Args = append(st.long, p[5:]...)
			st.long = nil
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

// Prepared registers the statement of a successful prepare response.
func (s *Session) Prepared(query []byte, response [][]byte) {
	if len(response) > 0 && len(response[0]) >= 5 && response[0][0] == 0 {
		s.stmts[binary.LittleEndian.Uint32(response[0][1:])] = &Stmt{Query: query, Response: response}
	}
}
