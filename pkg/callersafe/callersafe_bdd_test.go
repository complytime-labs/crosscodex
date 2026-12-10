//go:build !integration

package callersafe_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/complytime-labs/crosscodex/pkg/callersafe"
)

var _ = Describe("Caller-safe error messages", func() {
	// cause stands in for detail a backend must never return to its caller.
	cause := errors.New(`Post "https://litellm:4443/v1/chat/completions": context deadline exceeded`)
	const advice = "The model server did not answer in time. Nothing was stored. Retry the import."

	It("returns the vouched message, not the cause, from a marked error inside a Connect error", func() {
		err := connect.NewError(connect.CodeUnavailable, callersafe.Wrap(advice, cause))
		msg, ok := callersafe.Message(err)
		Expect(ok).To(BeTrue())
		Expect(msg).To(Equal(advice))
		Expect(msg).NotTo(ContainSubstring("litellm"))
	})

	It("keeps the cause in Error and Unwrap, for the server log and errors.Is", func() {
		err := callersafe.Wrap(advice, cause)
		Expect(err.Error()).To(Equal(advice + ": " + cause.Error()))
		Expect(err).To(MatchError(cause))
	})

	It("finds the marker through further wrapping", func() {
		err := fmt.Errorf("parse catalog: %w", callersafe.Wrap(advice, cause))
		msg, ok := callersafe.Message(err)
		Expect(ok).To(BeTrue())
		Expect(msg).To(Equal(advice))
	})

	It("is not reported for an error without the marker, whatever its text", func() {
		for _, err := range []error{
			nil,
			cause,
			errors.New(advice),
			connect.NewError(connect.CodeUnavailable, errors.New(advice)),
		} {
			msg, ok := callersafe.Message(err)
			Expect(ok).To(BeFalse(), "%v", err)
			Expect(msg).To(BeEmpty())
		}
	})

	// The marker is a Go type, so it cannot be sent: a Connect peer, trusted
	// or not, can only send text, and its error arrives unmarked.
	It("does not survive a Connect hop, so a remote peer cannot vouch for its own text", func() {
		mux := http.NewServeMux()
		mux.Handle("/test.Echo/Fail", connect.NewUnaryHandler("/test.Echo/Fail",
			func(context.Context, *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
				return nil, connect.NewError(connect.CodeUnavailable, callersafe.Wrap(advice, cause))
			}))
		server := httptest.NewServer(mux)
		defer server.Close()

		client := connect.NewClient[emptypb.Empty, emptypb.Empty](server.Client(), server.URL+"/test.Echo/Fail")
		_, err := client.CallUnary(context.Background(), connect.NewRequest(&emptypb.Empty{}))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		Expect(err.Error()).To(ContainSubstring(advice), "the text crosses the hop")
		_, ok := callersafe.Message(err)
		Expect(ok).To(BeFalse(), "the marker must not")
	})

	DescribeTable("withholds a marked message that is not one printable line within the bound",
		func(message string) {
			_, ok := callersafe.Message(callersafe.Wrap(message, cause))
			Expect(ok).To(BeFalse())
		},
		Entry("an empty message", ""),
		Entry("a blank message", "   "),
		Entry("a message over MaxMessageBytes", strings.Repeat("a", callersafe.MaxMessageBytes+1)),
		Entry("a message with a newline", "Retry.\nERROR: forged second line"),
		Entry("a message with a terminal escape", "Retry.\x1b[2J"),
		Entry("a message with a bidi override", "Retry.\u202e"),
		Entry("a message that is not valid UTF-8", "Retry.\xff"),
	)

	It("accepts a message of exactly MaxMessageBytes", func() {
		message := strings.Repeat("a", callersafe.MaxMessageBytes)
		msg, ok := callersafe.Message(callersafe.Wrap(message, cause))
		Expect(ok).To(BeTrue())
		Expect(msg).To(Equal(message))
	})

	It("has an Error with only the message when there is no cause", func() {
		Expect(callersafe.Wrap(advice, nil).Error()).To(Equal(advice))
	})
})
