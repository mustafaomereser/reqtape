package proc

import (
	"context"
	"net"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if addr := os.Getenv("FRAGILE_APP"); addr != "" {
		fragile(addr)
	}
	os.Exit(m.Run())
}

// fragile is an app that crashes if a client connects while it is starting.
func fragile(addr string) {
	time.Sleep(100 * time.Millisecond)
	l, err := net.Listen("tcp", addr)
	if err != nil {
		os.Exit(3)
	}
	l.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := l.Accept(); err == nil {
		os.Exit(2)
	}
	l.(*net.TCPListener).SetDeadline(time.Time{})
	for {
		if c, err := l.Accept(); err == nil {
			c.Close()
		}
	}
}

func TestStart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux tells who is listening")
	}
	for range 10 {
		l, err := Reserve()
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		app, err := Start(ctx, addr, []string{os.Args[0]}, []string{"FRAGILE_APP=" + addr}, os.Stdout, os.Stderr)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if app.Exited() {
			t.Fatal("the app crashed while it was starting")
		}
		app.Stop()
	}
}
