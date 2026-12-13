package player

import (
	"bufio"
	"net"
	"strconv"
	"time"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// ServeMongo is a MongoDB server that answers from the recording.
func (p *Player) ServeMongo(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			p.mongo(conn)
		}()
	}
}

func (p *Player) mongo(conn net.Conn) error {
	r := bufio.NewReader(conn)
	for id := int32(1); ; id++ {
		m, err := mongowire.Read(r)
		if err != nil {
			return err
		}
		doc, err := p.mongoAnswer(m)
		if err != nil {
			return err
		}
		if m.Silent {
			continue
		}
		if err := mongowire.Write(conn, m.Answer(id, doc)); err != nil {
			return err
		}
	}
}

func (p *Player) mongoAnswer(m *mongowire.Message) ([]byte, error) {
	ok := mongowire.Double("ok", 1)
	name := m.Name()
	switch {
	case mongowire.Handshake(name):
		return p.mongoHello(), nil
	case mongowire.Login(name):
		// Drivers also verify the server, which takes the real password.
		return mongoError(18, "reqtape cannot log clients in: use a connection string without user and password"), nil
	}
	query, err := m.Format()
	if err != nil {
		return nil, err
	}
	e, kind := p.lookup(wire.Command{Op: mongowire.Op, Query: query})
	switch {
	case e != nil:
		return e.Response[0], nil
	case kind == tape.Missing:
		return mongoError(8000, "reqtape: command was not recorded: "+string(query[:min(len(query), 300)])), nil
	case kind == tape.Assumed:
		return mongowire.Document(mongowire.Int("n", 1), mongowire.Int("nModified", 1), ok), nil
	}
	return mongowire.Document(ok), nil
}

func mongoError(code int, text string) []byte {
	return mongowire.Document(mongowire.Double("ok", 0), mongowire.String("errmsg", text), mongowire.Int("code", code))
}

func (p *Player) mongoHello() []byte {
	number := func(name string, otherwise int) mongowire.Element {
		if n, err := strconv.Atoi(p.tape.MongoSettings[name]); err == nil {
			otherwise = n
		}
		return mongowire.Int(name, otherwise)
	}
	list := []mongowire.Element{
		mongowire.Bool("helloOk", true), mongowire.Bool("ismaster", true), mongowire.Bool("isWritablePrimary", true),
		mongowire.Int("maxBsonObjectSize", 16<<20), mongowire.Int("maxMessageSizeBytes", 48_000_000), mongowire.Int("maxWriteBatchSize", 100_000),
		mongowire.Date("localTime", time.Now()), number("logicalSessionTimeoutMinutes", 30),
		number("minWireVersion", 0), number("maxWireVersion", 21), mongowire.Bool("readOnly", false),
	}
	if msg := p.tape.MongoSettings["msg"]; msg != "" {
		list = append(list, mongowire.String("msg", msg))
	}
	return mongowire.Document(append(list, mongowire.Double("ok", 1))...)
}
