package recorder

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"github.com/mustafaomereser/reqtape/internal/localtls"
	"net"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/wire"
)

// mysqlSide is one end of a login. Both ends count their packets separately,
// because the server may see some that the client does not.
type mysqlSide struct {
	conn net.Conn
	r    *bufio.Reader
	seq  byte // of the next packet to write
}

func (s *mysqlSide) read() ([]byte, error) {
	p, err := wire.ReadPacket(s.r)
	if err != nil {
		return nil, err
	}
	s.seq = p.Seq + 1
	if p.Payload == nil {
		p.Payload = []byte{}
	}
	return p.Payload, nil
}

func (s *mysqlSide) write(b []byte) (err error) {
	s.seq, err = wire.WritePacket(s.conn, s.seq, b)
	return err
}

// relayAuth passes the login through and starts TLS with the server. None of it is
// recorded. It returns false when the server refused the client.
func (r *Recorder) relayAuth(client, server *mysqlSide) (bool, error) {
	greeting, err := server.read()
	if err != nil {
		return false, err
	}
	if len(greeting) > 0 && greeting[0] == 0xff {
		return false, client.write(greeting)
	}
	hasTLS := wire.OffersTLS(greeting)
	version, err := wire.RestrictGreeting(greeting)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	r.version = version
	r.mu.Unlock()
	nonce := wire.Nonce(greeting)
	if r.LocalTLS != nil {
		greeting = wire.OfferTLS(greeting)
	}
	if err := client.write(greeting); err != nil {
		return false, err
	}
	hello, err := client.read()
	if err != nil {
		return false, nil // port checks connect and leave
	}
	clientTLS := r.LocalTLS != nil && wire.AsksTLS(hello)
	if clientTLS {
		seq := client.seq
		secured, err := localtls.Server(client.conn, client.r, r.LocalTLS)
		if err != nil {
			return false, err
		}
		client.conn, client.r, client.seq = secured, bufio.NewReader(secured), seq
		if hello, err = client.read(); err != nil {
			return false, err
		}
	}
	if err := wire.RestrictClient(hello); err != nil {
		return false, err
	}
	if r.DB.tls != nil {
		if !hasTLS {
			return false, errors.New("the MySQL server does not offer TLS")
		}
		hello = wire.WithTLS(hello)
		if err := server.write(hello[:32]); err != nil { // announces TLS
			return false, err
		}
		seq := server.seq
		if server.conn, err = r.DB.secure(server.conn); err != nil {
			return false, err
		}
		server.r, server.seq = bufio.NewReader(server.conn), seq
	}
	if err := server.write(hello); err != nil {
		return false, err
	}
	for {
		b, err := server.read()
		if err != nil {
			return false, err
		}
		if len(b) == 0 {
			return false, errors.New("empty authentication packet")
		}
		if r.DB.tls == nil && clientTLS && len(b) == 2 && b[0] == 1 && b[1] == 4 {
			// The client will send its password as it is, trusting TLS. The server
			// has no TLS and wants it encrypted with its key.
			if err := client.write(b); err != nil {
				return false, err
			}
			password, err := client.read()
			if err != nil {
				return false, err
			}
			if err := sendPassword(server, password, nonce); err != nil {
				return false, err
			}
			continue
		}
		if r.DB.tls != nil && !clientTLS && len(b) == 2 && b[0] == 1 && b[1] == 4 {
			// The server wants the password as it is, trusting TLS. The client has an
			// unencrypted connection and expects to encrypt the password with a key.
			password, err := askPassword(client, b, nonce)
			if err != nil {
				return false, err
			}
			if err := server.write(password); err != nil {
				return false, err
			}
			continue
		}
		if err := client.write(b); err != nil {
			return false, err
		}
		switch {
		case b[0] == 0x00:
			return true, nil
		case b[0] == 0xff:
			return false, nil
		case b[0] == 0x01 && len(b) == 2 && b[1] == 3: // fast authentication succeeded
			continue
		case b[0] == 0xfe && len(b) > 21: // another method with its own nonce
			nonce = b[len(b)-21 : len(b)-1]
		}
		answer, err := client.read()
		if err != nil {
			return false, err
		}
		if err := server.write(answer); err != nil {
			return false, err
		}
	}
}

var passwordKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

// askPassword plays the server's part of caching_sha2_password on a connection
// without TLS. The password stays in memory and is only sent to the server.
func askPassword(client *mysqlSide, request, nonce []byte) ([]byte, error) {
	if err := client.write(request); err != nil {
		return nil, err
	}
	answer, err := client.read()
	if err != nil {
		return nil, err
	}
	if len(answer) != 1 || answer[0] != 2 {
		return nil, errors.New("the client did not ask for the server's public key")
	}
	key, err := passwordKey()
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	if err := client.write(append([]byte{1}, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})...)); err != nil {
		return nil, err
	}
	if answer, err = client.read(); err != nil {
		return nil, err
	}
	password, err := rsa.DecryptOAEP(sha1.New(), nil, key, answer, nil)
	if err != nil || len(nonce) == 0 {
		return nil, errors.New("cannot read the client's password")
	}
	for i := range password {
		password[i] ^= nonce[i%len(nonce)]
	}
	return password, nil
}

// sendPassword plays the client's part of caching_sha2_password on a connection
// without TLS: it asks for the server's key and sends the password encrypted.
func sendPassword(server *mysqlSide, password, nonce []byte) error {
	if err := server.write([]byte{2}); err != nil {
		return err
	}
	answer, err := server.read()
	if err != nil {
		return err
	}
	block, _ := pem.Decode(answer[min(1, len(answer)):])
	if len(answer) == 0 || answer[0] != 1 || block == nil || len(nonce) == 0 {
		return errors.New("the MySQL server did not send its public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := parsed.(*rsa.PublicKey)
	if err != nil || !ok {
		return errors.New("cannot read the MySQL server's public key")
	}
	if len(password) == 0 || password[len(password)-1] != 0 {
		password = append(password, 0)
	}
	mixed := make([]byte, len(password))
	for i := range password {
		mixed[i] = password[i] ^ nonce[i%len(nonce)]
	}
	encrypted, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, key, mixed, nil)
	if err != nil {
		return err
	}
	return server.write(encrypted)
}

// mysqlReadOnly makes the server itself refuse writes on this connection.
func mysqlReadOnly(server net.Conn, r *bufio.Reader) error {
	if _, err := wire.WritePacket(server, 0, append([]byte{wire.ComQuery}, "SET SESSION TRANSACTION READ ONLY"...)); err != nil {
		return err
	}
	failed := false
	err := wire.ReadResponse(r, wire.ComQuery, func(p wire.Packet) error {
		failed = failed || p.Payload[0] == 0xff
		return nil
	})
	if err == nil && failed {
		err = errors.New("the MySQL server does not support read-only sessions")
	}
	return err
}

// startupWith adds a setting to a PostgreSQL startup message. Set this way, it also
// survives RESET ALL.
func startupWith(raw []byte, name, value string) []byte {
	out := append([]byte(nil), raw[:len(raw)-1]...)
	out = append(out, name+"\x00"+value+"\x00\x00"...)
	binary.BigEndian.PutUint32(out, uint32(len(out)))
	return out
}
