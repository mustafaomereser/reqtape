package main

import (
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/mustafaomereser/reqtape/internal/appenv"
	"github.com/mustafaomereser/reqtape/internal/mask"
	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/recorder"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// recordSettings are the flags shared by the commands that record.
type recordSettings struct {
	db, pg, redis, mongo, upstreamCA, mask, keep *string
	noMask                                       *bool
	tcp                                          *settings
	failOn                                       *textList
}

func recordFlags(fs *flag.FlagSet) recordSettings {
	tcp, failOn := &settings{}, &textList{}
	fs.Var(tcp, "tcp", "another service to record, as NAME=HOST:PORT, e.g. memcached=127.0.0.1:11211; repeatable, needs cmd")
	fs.Var(failOn, "fail-on", `record a response that contains this text whatever its status, e.g. "Fatal error"; repeatable`)
	return recordSettings{
		tcp:        tcp,
		failOn:     failOn,
		db:         fs.String("db", "127.0.0.1:3306", "address of the real MySQL server; here and below, tls://HOST:PORT encrypts the connection and tls+insecure:// also accepts any certificate"),
		pg:         fs.String("pg", "", "address of the real PostgreSQL server, e.g. 127.0.0.1:5432"),
		redis:      fs.String("redis", "", "address of the real Redis server, e.g. 127.0.0.1:6379, sentinel://HOST:PORT/NAME to find the master through Sentinel, or cluster://HOST:PORT for one node of a Redis Cluster"),
		mongo:      fs.String("mongo", "", "address of the real MongoDB server, e.g. 127.0.0.1:27017; for a replica set, its members separated by commas"),
		upstreamCA: fs.String("upstream-ca", "", "PEM file with extra CAs to trust for databases and outbound calls"),
		noMask:     fs.Bool("no-mask", false, "store passwords, tokens and personal data as they are"),
		mask:       fs.String("mask", "", "more fields to mask, comma separated: name or table.column, * allowed"),
		keep:       fs.String("keep", "", "fields and cookies to store as they are, comma separated, * allowed"),
	}
}

// kit has what every recorder of one reqtape process shares.
type kit struct {
	envDir    string // certificate and settings for the app
	others    map[string]string
	ca        *outbound.CA
	transport *http.Transport
	recorder  func() *recorder.Recorder
	errc      chan error
}

func (f recordSettings) kit(c common, envDir string, readOnly bool) (*kit, error) {
	k := &kit{envDir: envDir, errc: make(chan error, 1)}
	var err error
	if k.others, err = services(*f.tcp); err != nil {
		return nil, err
	}
	for name := range k.others {
		if c.listen[name] != nil {
			return nil, fmt.Errorf("--tcp %s: %s has its own flag", name, name)
		}
	}
	if readOnly && len(k.others) > 0 {
		return nil, errors.New("--tcp is not possible read-only: reqtape does not know which requests of such a service change data")
	}
	roots, err := loadRoots(*f.upstreamCA)
	if err != nil {
		return nil, err
	}
	var servers [4]recorder.Server
	for i, addr := range []string{*f.db, *f.pg, *f.redis, *f.mongo} {
		if servers[i], err = recorder.ParseServer(addr, roots); err != nil {
			return nil, err
		}
	}
	if k.transport, err = upstream(roots, *c.outListen); err != nil {
		return nil, err
	}
	if k.ca, err = outbound.Load(time.Now()); err != nil {
		return nil, err
	}
	if err := tape.Init(*c.dir); err != nil {
		return nil, err
	}
	// Read-only, PHP must not send mail either.
	if err := appenv.Write(envDir, k.ca.PEM, readOnly); err != nil {
		return nil, err
	}
	k.recorder = func() *recorder.Recorder {
		r := &recorder.Recorder{Dir: *c.dir, DB: servers[0], Postgres: servers[1], Redis: servers[2], Mongo: servers[3],
			ReadOnly: readOnly, Services: slices.Sorted(maps.Keys(k.others)), LocalTLS: k.ca.Local(), FailOn: *f.failOn}
		if !*f.noMask {
			r.Mask = func(t *tape.Tape) (masked *tape.Tape, err error) {
				defer func() { // a recording is worth less than the site
					if p := recover(); p != nil {
						masked, err = nil, fmt.Errorf("masking failed: %v", p)
					}
				}()
				return mask.Tape(t, commaList(*f.mask), commaList(*f.keep))
			}
		}
		return r
	}
	return k, nil
}

// serve runs the proxies that belong to one recorder and returns the addresses of
// the databases.
func (k *kit) serve(r *recorder.Recorder, outl net.Listener, listen func(name string) string) (map[string]string, error) {
	addrs := map[string]string{}
	for _, d := range r.Databases() {
		l, err := net.Listen("tcp", listen(d.Name))
		if err != nil {
			return nil, err
		}
		addrs[d.Name] = l.Addr().String()
		go func() { k.errc <- d.Serve(r, l) }()
	}
	if err := serveSentinel(addrs); err != nil {
		return nil, err
	}
	go func() { k.errc <- (&outbound.Proxy{CA: k.ca, Handler: r.Outbound(k.transport)}).Serve(outl) }()
	return addrs, nil
}

// loadRoots returns the system's CAs and those in file, or nil without a file.
func loadRoots(file string) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("no certificates in %s", file)
	}
	return pool, nil
}
