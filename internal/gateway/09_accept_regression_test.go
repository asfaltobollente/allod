package gateway

// Test di regressione per il prompt 09 (connessioni mute che bloccano Accept).
// Copiare in internal/gateway/ — deve FALLIRE prima del fix e PASSARE dopo.

import (
	"net"
	"testing"
	"time"
)

func TestRegression09_IdleConnectionsDoNotBlockAccept(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &sniffListener{underlying: raw, extPort: 1}
	defer l.Close()

	accepted := make(chan time.Time, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- time.Now()
			c.Close()
		}
	}()

	// Attaccante: 3 connessioni che non inviano nulla.
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", raw.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	time.Sleep(100 * time.Millisecond)

	// Client legittimo: invia subito il primo byte di un ClientHello TLS.
	start := time.Now()
	c, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte{0x16}); err != nil {
		t.Fatal(err)
	}

	select {
	case ts := <-accepted:
		if d := ts.Sub(start); d > time.Second {
			t.Fatalf("connessione legittima accettata dopo %v: Accept è bloccato dalle connessioni mute", d.Round(100*time.Millisecond))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("connessione legittima mai accettata")
	}
}
