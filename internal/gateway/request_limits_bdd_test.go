//go:build !integration

package gateway_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	crosscodexv1connect "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/internal/testcerts"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/tlsconfig"
)

// endless is a request body that never ends, so a server that reads a whole
// request before answering never answers it.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

var _ = Describe("Gateway request limits", Ordered, ContinueOnFailure, func() {
	const maxUpload = 4096

	var (
		base             string
		noCert, withCert *http.Client
	)

	BeforeAll(func() {
		dir := GinkgoT().TempDir()
		pki, err := testcerts.Generate()
		Expect(err).NotTo(HaveOccurred())
		Expect(pki.WriteToDir(dir)).To(Succeed())
		reg, err := authn.NewRegistry(nil, []authn.Authenticator{
			fixedIdentity{id: &authn.Identity{Subject: "alice", TenantID: "acme", Method: authn.AuthMethodMTLS}},
		})
		Expect(err).NotTo(HaveOccurred())
		srv, err := gateway.NewServer(context.Background(), gateway.ServerConfig{
			Addr: "127.0.0.1:0",
			TLS: config.TLSConfig{
				Mode: "mutual",
				CA:   filepath.Join(dir, "ca.pem"),
				Cert: filepath.Join(dir, "server.pem"),
				Key:  filepath.Join(dir, "server-key.pem"),
			},
			Service: gateway.NewService(gateway.WithAuthn(reg), gateway.WithMaxUploadSize(maxUpload),
				gateway.WithAdminBackend(gateway.NewPoolAdminBackend(&fakeHealthPool{status: &db.HealthStatus{Connected: true}}))),
			Admin:        &fakeAdminService{},
			TenantStatus: &fakeTenantStatus{active: true},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Start()).To(Succeed())
		DeferCleanup(func() { _ = srv.Shutdown(context.Background()) })
		base = "https://" + srv.Addr()

		clientTLS, err := tlsconfig.BuildTLSConfig(context.Background(), config.TLSConfig{
			Mode: "mutual",
			CA:   filepath.Join(dir, "ca.pem"),
			Cert: filepath.Join(dir, "client.pem"),
			Key:  filepath.Join(dir, "client-key.pem"),
		}, "")
		Expect(err).NotTo(HaveOccurred())
		withCert = &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS, ForceAttemptHTTP2: true}}
		anonymous := clientTLS.Clone()
		anonymous.Certificates, anonymous.GetClientCertificate = nil, nil
		noCert = &http.Client{Transport: &http.Transport{TLSClientConfig: anonymous, ForceAttemptHTTP2: true}}
	})

	post := func(client *http.Client, path, contentType, encoding string, body io.Reader) (int, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, body)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", contentType)
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred(), "the server did not answer before reading the whole body")
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(got)
	}

	DescribeTable("refuses a caller with no client certificate without reading its request",
		func(procedure string) {
			status, body := post(noCert, procedure, "application/proto", "", endless{})
			Expect(status).To(Equal(http.StatusUnauthorized))
			Expect(body).To(ContainSubstring("authentication failed"))
		},
		Entry("gateway service", crosscodexv1connect.GatewayServiceSubmitDocumentProcedure),
		Entry("admin service", crosscodexv1connect.AdminServiceListHoldsProcedure),
		Entry("edge cleaning service", "/"+crosscodexv1connect.EdgeCleaningServiceName+"/Any"),
	)

	It("refuses a caller with no client certificate on a streaming RPC", func() {
		client := crosscodexv1connect.NewGatewayServiceClient(noCert, base)
		_, err := client.StreamDocument(context.Background()).CloseAndReceive()
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
	})

	It("answers Health for a caller with no client certificate", func() {
		resp, err := crosscodexv1connect.NewGatewayServiceClient(noCert, base).
			Health(context.Background(), connect.NewRequest(&pb.HealthRequest{}))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Msg.GetStatus()).To(Equal(pb.HealthStatus_HEALTH_STATUS_HEALTHY))
	})

	It("stops reading an oversized Health request", func() {
		status, body := post(noCert, crosscodexv1connect.GatewayServiceHealthProcedure, "application/proto", "", endless{})
		Expect(status).To(Equal(http.StatusTooManyRequests))
		Expect(body).To(ContainSubstring("resource_exhausted"))
	})

	It("refuses a small Health request that decompresses to a large one", func() {
		var bomb bytes.Buffer
		zw := gzip.NewWriter(&bomb)
		_, err := zw.Write(make([]byte, 8<<20))
		Expect(err).NotTo(HaveOccurred())
		Expect(zw.Close()).To(Succeed())
		Expect(bomb.Len()).To(BeNumerically("<", 64<<10))

		status, body := post(noCert, crosscodexv1connect.GatewayServiceHealthProcedure, "application/proto", "gzip", &bomb)
		Expect(status).To(Equal(http.StatusTooManyRequests))
		Expect(body).To(ContainSubstring("resource_exhausted"))
	})

	It("refuses an authenticated request larger than an upload can be", func() {
		_, err := crosscodexv1connect.NewGatewayServiceClient(withCert, base).
			ListCatalogs(context.Background(), connect.NewRequest(&pb.ListCatalogsRequest{
				TenantContext: &pb.TenantContext{TenantId: strings.Repeat("a", 2<<20)},
			}))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeResourceExhausted))
	})

	DescribeTable("applies server.max_upload_size to an upload sent in one message",
		func(size int, opt connect.ClientOption, wantCode connect.Code, wantMsg string) {
			_, err := crosscodexv1connect.NewGatewayServiceClient(withCert, base, opt).
				SubmitDocument(context.Background(), connect.NewRequest(&pb.SubmitDocumentRequest{
					Source: &pb.SubmitDocumentRequest_Content{Content: make([]byte, size)},
				}))
			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			Expect(err.Error()).To(ContainSubstring(wantMsg))
		},
		Entry("one byte over", maxUpload+1, connect.WithClientOptions(), connect.CodeResourceExhausted, "upload exceeds maximum size of 4096 bytes"),
		Entry("exactly at the limit", maxUpload, connect.WithClientOptions(), connect.CodeUnavailable, "required backends not configured"),
		Entry("exactly at the limit, base64 in JSON", maxUpload, connect.WithProtoJSON(), connect.CodeUnavailable, "required backends not configured"),
	)
})

var _ = Describe("Gateway message limit", func() {
	DescribeTable("leaves room for the largest upload in either encoding",
		func(maxUpload int) {
			limit := gateway.ExportMaxMessageBytes(gateway.NewService(gateway.WithMaxUploadSize(maxUpload)))
			base64Len := (maxUpload + 2) / 3 * 4
			Expect(limit).To(BeNumerically(">", base64Len))
			Expect(limit).To(BeNumerically("<=", base64Len+(1<<20)))
		},
		Entry("the default", 128<<20),
		Entry("small", 1),
	)

	DescribeTable("never becomes unlimited",
		func(maxUpload int) {
			Expect(gateway.ExportMaxMessageBytes(gateway.NewService(gateway.WithMaxUploadSize(maxUpload)))).To(BeNumerically(">", 0))
		},
		Entry("zero", 0),
		Entry("negative", -5<<20),
	)
})

var _ = Describe("Health request body deadline", func() {
	It("stops waiting for a body that never arrives", func() {
		read := make(chan error, 1)
		handler := gateway.ExportGateRPC(gateway.NewService(), 50*time.Millisecond, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			read <- err
		}))
		srv := httptest.NewServer(handler)
		defer srv.Close()

		pr, pw := io.Pipe()
		defer pw.Close()
		go func() {
			resp, err := http.Post(srv.URL+crosscodexv1connect.GatewayServiceHealthProcedure, "application/proto", pr)
			if err == nil {
				resp.Body.Close()
			}
		}()
		Eventually(read, "5s").Should(Receive(HaveOccurred()))
	})

	DescribeTable("tells the caller its request was late, not the server's address",
		func(contentType, encoding string) {
			_, health := crosscodexv1connect.NewGatewayServiceHandler(gateway.NewService())
			srv := httptest.NewServer(gateway.ExportGateRPC(gateway.NewService(), 50*time.Millisecond, health))
			defer srv.Close()

			pr, pw := io.Pipe()
			defer pw.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+crosscodexv1connect.GatewayServiceHealthProcedure, pr)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", contentType)
			if encoding != "" {
				req.Header.Set("Content-Encoding", encoding)
			}
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			reply, err := httputil.DumpResponse(resp, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(reply)).To(ContainSubstring("request body not received within 50ms"))
			Expect(string(reply)).NotTo(ContainSubstring("127.0.0.1"))
			Expect(string(reply)).NotTo(ContainSubstring("i/o timeout"))
		},
		Entry("Connect, protobuf", "application/proto", ""),
		Entry("Connect, JSON", "application/json", ""),
		Entry("Connect, gzip", "application/proto", "gzip"),
		Entry("gRPC-Web", "application/grpc-web+proto", ""),
	)
})
