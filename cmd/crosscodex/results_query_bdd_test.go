package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	connectrpc "connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
)

// fakeQueryClient serves QueryGraph from resp or err; other
// GatewayServiceClient methods panic through the nil embed.
type fakeQueryClient struct {
	crosscodexv1connect.GatewayServiceClient
	resp *pb.QueryResponse
	err  error
}

func (f *fakeQueryClient) QueryGraph(context.Context, *connectrpc.Request[pb.QueryGraphRequest]) (*connectrpc.Response[pb.QueryGraphResponse], error) {
	if f.err != nil {
		return nil, f.err
	}
	return connectrpc.NewResponse(&pb.QueryGraphResponse{Response: f.resp}), nil
}

func scalar(s string) *pb.GraphValue { return &pb.GraphValue{Value: &pb.GraphValue_Scalar{Scalar: s}} }

func queryRow(vs ...*pb.GraphValue) *pb.GraphRow { return &pb.GraphRow{Values: vs} }

var _ = Describe("results query", func() {
	var fake *fakeQueryClient

	run := func(args ...string) (string, error) {
		cmd := newResultsCmd(&cliState{client: fake})
		cmd.PersistentFlags().Bool("json", false, "output as JSON") // root-level in production
		stdout, _, err := execute(cmd, append([]string{"query", "MATCH (n) RETURN n"}, args...)...)
		return stdout, err
	}

	It("prints one aligned line per row and the row count, not protobuf text", func() {
		fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 2, Rows: []*pb.GraphRow{
			queryRow(scalar(`["Control"]`), scalar("4100")),
			queryRow(scalar(`["Container"]`), scalar("255")),
		}}}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("rows:{"))
		Expect(out).To(MatchRegexp(`(?m)^\["Control"\]\s+4100$`))
		Expect(out).To(MatchRegexp(`(?m)^\["Container"\]\s+255$`))
		Expect(out).To(HaveSuffix("2 rows\n"))
	})

	It("says 1 row for a single row", func() {
		fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 1, Rows: []*pb.GraphRow{queryRow(scalar("x"))}}}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(HaveSuffix("1 row\n"))
	})

	DescribeTable("renders each value variant as one readable cell",
		func(v *pb.GraphValue, want string) {
			fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 1, Rows: []*pb.GraphRow{queryRow(v)}}}
			out, err := run()
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Split(out, "\n")[0]).To(Equal(want))
		},
		Entry("scalar", scalar("hello"), "hello"),
		Entry("integer", &pb.GraphValue{Value: &pb.GraphValue_Integer{Integer: -7}}, "-7"),
		Entry("float", &pb.GraphValue{Value: &pb.GraphValue_FloatVal{FloatVal: 0.25}}, "0.25"),
		Entry("boolean", &pb.GraphValue{Value: &pb.GraphValue_Boolean{Boolean: true}}, "true"),
		Entry("null (no value set)", &pb.GraphValue{}, "null"),
		Entry("node with sorted properties", &pb.GraphValue{Value: &pb.GraphValue_Node{Node: &pb.Node{
			NodeId: "cat/AC-1", Label: "Control", Properties: map[string]string{"title": "Access", "id": "AC-1"},
		}}}, "(cat/AC-1:Control {id: AC-1, title: Access})"),
		Entry("node without properties", &pb.GraphValue{Value: &pb.GraphValue_Node{Node: &pb.Node{NodeId: "n1", Label: "Container"}}},
			"(n1:Container)"),
		Entry("edge with endpoints and properties", &pb.GraphValue{Value: &pb.GraphValue_Edge{Edge: &pb.Edge{
			EdgeId: "e1", SourceNodeId: "a", TargetNodeId: "b", Label: "PARENT_OF", Properties: map[string]string{"w": "1"},
		}}}, "(a)-[e1:PARENT_OF {w: 1}]->(b)"),
	)

	It("keeps a null cell in a row aligned with its neighbours", func() {
		fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 1, Rows: []*pb.GraphRow{queryRow(scalar("a"), &pb.GraphValue{}, scalar("c"))}}}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(MatchRegexp(`(?m)^a\s+null\s+c$`))
	})

	It("strips terminal control characters from every cell kind and keeps each row on one line", func() {
		hostile := "x\x1b[31mred\x1b[0m\ny\u202ez"
		fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 3, Rows: []*pb.GraphRow{
			queryRow(scalar(hostile)),
			queryRow(&pb.GraphValue{Value: &pb.GraphValue_Node{Node: &pb.Node{NodeId: hostile, Label: hostile, Properties: map[string]string{hostile: hostile}}}}),
			queryRow(&pb.GraphValue{Value: &pb.GraphValue_Edge{Edge: &pb.Edge{EdgeId: hostile, SourceNodeId: hostile, TargetNodeId: hostile, Label: hostile, Properties: map[string]string{hostile: hostile}}}}),
		}}}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("\x1b"))
		Expect(out).NotTo(ContainSubstring("\u202e"))
		Expect(strings.Count(out, "\n")).To(Equal(4), "three rows and the count, no cell line breaks")
	})

	It("says there are no rows for an empty result", func() {
		fake = &fakeQueryClient{resp: &pb.QueryResponse{}}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("No rows\n"))
	})

	It("says there are no rows when the server returns no response", func() {
		fake = &fakeQueryClient{}
		out, err := run()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("No rows\n"))
	})

	It("keeps the machine format: JSON carries the cypher and the structured response", func() {
		fake = &fakeQueryClient{resp: &pb.QueryResponse{RowCount: 1, Rows: []*pb.GraphRow{queryRow(scalar("4100"))}}}
		out, err := run("--json")
		Expect(err).NotTo(HaveOccurred())
		var got map[string]any
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("cypher", "MATCH (n) RETURN n"))
		Expect(got).To(HaveKey("results"))
		Expect(out).To(ContainSubstring("4100"))
	})

	It("reports a query failure", func() {
		fake = &fakeQueryClient{err: connectrpc.NewError(connectrpc.CodeInvalidArgument, errors.New("bad cypher"))}
		_, err := run()
		Expect(err).To(MatchError(ContainSubstring("failed to query graph")))
	})
})
