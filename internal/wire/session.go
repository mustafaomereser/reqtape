package wire

import "encoding/binary"

// Command, bağlantıya özgü deyim numarasından arındırılmış komuttur.
type Command struct {
	Op    byte
	Query []byte // SQL; deyim komutlarında prepare edilen SQL
	Args  []byte // bağlanan parametrelerin ham hali
	Stmt  *Stmt  // deyim komutlarında, biliniyorsa
}

// Stmt hazırlanmış bir deyimdir.
type Stmt struct {
	Query    []byte
	Response [][]byte // prepare cevabı
	long     []byte
}

// Session bir bağlantıdaki hazırlanmış deyimleri izler.
type Session struct{ stmts map[uint32]*Stmt }

func NewSession() *Session { return &Session{stmts: map[uint32]*Stmt{}} }

// Decode ham komutu çözer.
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

// Prepared, başarılı bir prepare cevabındaki deyimi kaydeder.
func (s *Session) Prepared(query []byte, response [][]byte) {
	if len(response) > 0 && len(response[0]) >= 5 && response[0][0] == 0 {
		s.stmts[binary.LittleEndian.Uint32(response[0][1:])] = &Stmt{Query: query, Response: response}
	}
}
