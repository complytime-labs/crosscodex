package natsbus_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("Client.PublishConfirmed", func() {
	const subject = "crosscodex.results.acme.requires.job-1"
	var ctx context.Context

	BeforeEach(func() {
		var err error
		ctx, err = tenant.WithTenant(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())
	})

	// connect returns a client of srvURL whose publishes wait ackTimeout for
	// the server, and a channel receiving every message on subject.
	connect := func(srvURL string, ackTimeout time.Duration) (natsbus.Client, chan *natsbus.Message) {
		c, err := natsbus.New(config.NATSConfig{URL: srvURL, PublishAckTimeout: ackTimeout})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		got := make(chan *natsbus.Message, 4)
		sub, err := c.Subscribe(ctx, subject, func(_ context.Context, msg *natsbus.Message) error {
			got <- msg
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sub.Unsubscribe)
		return c, got
	}

	It("returns once the server has the message, which subscribers then receive", func() {
		srv := startExternalServer()
		c, got := connect(srv.ClientURL(), 5*time.Second)

		Expect(c.PublishConfirmed(ctx, subject, []byte("result"), map[string][]string{"X-Task-Id": {"t-1"}})).To(Succeed())

		var msg *natsbus.Message
		Eventually(got, 5*time.Second).Should(Receive(&msg))
		Expect(msg.Data).To(Equal([]byte("result")))
		Expect(msg.Headers["X-Task-Id"]).To(Equal([]string{"t-1"}))
	})

	It("reports ErrNotConfirmed within nats.publish_ack_timeout when the server cannot confirm", func() {
		srv := startExternalServer()
		c, _ := connect(srv.ClientURL(), 200*time.Millisecond)
		srv.Shutdown()
		Eventually(c.Connected).WithTimeout(10 * time.Second).Should(BeFalse())

		start := time.Now()
		err := c.PublishConfirmed(ctx, subject, []byte("result"), nil)

		Expect(err).To(MatchError(natsbus.ErrNotConfirmed))
		Expect(err).To(MatchError(ContainSubstring("did not confirm receipt within nats.publish_ack_timeout (200ms)")))
		Expect(err).To(MatchError(ContainSubstring("may be lost or may still arrive")))
		Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
	})

	It("refuses to publish, sending nothing, when nats.publish_ack_timeout is not positive", func() {
		srv := startExternalServer()
		c, got := connect(srv.ClientURL(), 0)

		err := c.PublishConfirmed(ctx, subject, []byte("result"), nil)

		Expect(err).To(MatchError(natsbus.ErrPublishFailed))
		Expect(err).To(MatchError(natsbus.ErrNotConfirmed))
		Expect(err).To(MatchError(ContainSubstring("set it to a positive duration such as 10s")))
		Consistently(got, 200*time.Millisecond).ShouldNot(Receive())
	})

	It("requires a tenant in the context, sending nothing", func() {
		srv := startExternalServer()
		c, got := connect(srv.ClientURL(), 5*time.Second)

		Expect(c.PublishConfirmed(context.Background(), subject, []byte("result"), nil)).To(MatchError(tenant.ErrNoTenant))
		Consistently(got, 200*time.Millisecond).ShouldNot(Receive())
	})
})
