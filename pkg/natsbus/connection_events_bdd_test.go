package natsbus_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// lockedLog is a log sink safe for the NATS client's callback goroutine.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

var _ = Describe("Client connection events", func() {
	It("logs losing the server, with the risk to task results, and logs the reconnect", func() {
		srv := startExternalServer()
		port := srv.Addr().(*net.TCPAddr).Port
		logs := &lockedLog{}
		c, err := natsbus.New(config.NATSConfig{URL: srv.ClientURL()},
			natsbus.WithLogger(slog.New(slog.NewTextHandler(logs, nil))), natsbus.WithReconnectWait(50*time.Millisecond))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)

		srv.Shutdown()
		Eventually(logs.String, 10*time.Second).Should(ContainSubstring("lost the connection to the NATS server"))
		Expect(logs.String()).To(ContainSubstring("level=WARN"))
		Expect(logs.String()).To(ContainSubstring("an analysis stage re-sends a task whose result never arrives"))

		restarted, err := natsserver.NewServer(&natsserver.Options{
			Host: "127.0.0.1", Port: port, JetStream: true,
			StoreDir: GinkgoT().TempDir(), NoLog: true, NoSigs: true,
		})
		Expect(err).NotTo(HaveOccurred())
		go restarted.Start()
		DeferCleanup(restarted.Shutdown)
		Eventually(logs.String, 10*time.Second).Should(ContainSubstring("reconnected to the NATS server"))
	})

	It("logs a slow consumer, whose messages the client dropped", func() {
		srv := startExternalServer()
		logs := &lockedLog{}
		c, err := natsbus.New(config.NATSConfig{URL: srv.ClientURL(), PublishAckTimeout: 10 * time.Second},
			natsbus.WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		ctx, err := tenant.WithTenant(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())

		const subject = "crosscodex.results.acme.requires.job-1"
		release := make(chan struct{})
		DeferCleanup(func() { close(release) })
		sub, err := c.Subscribe(ctx, subject, func(context.Context, *natsbus.Message) error {
			<-release
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sub.Unsubscribe)

		// The client holds at most 64 MiB for a subscription whose handler
		// is blocked; 70 messages of 1 MiB exceed it.
		payload := make([]byte, 1<<20-1024)
		for range 70 {
			Expect(c.PublishConfirmed(ctx, subject, payload, nil)).To(Succeed())
		}
		Eventually(logs.String, 10*time.Second).Should(ContainSubstring("slow consumer"))
		Expect(logs.String()).To(ContainSubstring("level=ERROR"))
		Expect(logs.String()).To(ContainSubstring("subject=" + subject))
	})
})
