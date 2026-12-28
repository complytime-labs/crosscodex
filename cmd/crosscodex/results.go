package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	connectrpc "connectrpc.com/connect"
	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
	analyzerresults "github.com/complytime-labs/crosscodex/pkg/analyzer/results"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newResultsCmd(state *cliState) *cobra.Command {
	resultsCmd := &cobra.Command{
		Use:   "results",
		Short: "View, export, and verify analysis results",
		RunE:  func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}

	resultsCmd.AddCommand(newResultsSummaryCmd(state))
	resultsCmd.AddCommand(newResultsExportCmd(state))
	resultsCmd.AddCommand(newResultsCandidatesCmd(state))
	resultsCmd.AddCommand(newResultsQueryCmd(state))
	resultsCmd.AddCommand(newResultsDebugCmd(state))
	resultsCmd.AddCommand(newResultsReviewCmd(state))
	resultsCmd.AddCommand(newResultsVoteCmd(state))
	resultsCmd.AddCommand(newResultsDetermineCmd(state))
	resultsCmd.AddCommand(newResultsVerifyCmd(state))

	return resultsCmd
}

func newResultsSummaryCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "summary <job-id>",
		Aliases: []string{"sum"},
		Short:   "Show mapping relationship counts by type",
		Long:    `Show the number of mappings of each relationship type produced by a job.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]

			if includeVetoed, _ := cmd.Flags().GetBool("include-vetoed"); includeVetoed {
				return errSummaryIncludeVetoed
			}
			req, err := mappingRequestFromFlags(cmd, jobID)
			if err != nil {
				return err
			}
			mappings, _, err := listAllMappings(cmd.Context(), state.client, req)
			if err != nil {
				return err
			}

			counts := make(map[string]int)
			for _, m := range mappings {
				counts[m.GetRelationshipType().String()]++
			}
			// Canonical lowercase name, not the raw flag, which is case-insensitive.
			stage := strings.ToLower(strings.TrimPrefix(req.GetStage().String(), "MAPPING_STAGE_"))
			scope := stage + " mappings"
			if req.GetExcludeRejected() {
				scope += ", without pairs the critique rejected"
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Summary for job %s (%s)\n\n", jobID, scope)
					fmt.Fprintf(w, "Total mappings: %d\n\n", len(mappings))
					fmt.Fprintf(w, "By relationship type:\n")
					for _, relType := range slices.Sorted(maps.Keys(counts)) {
						fmt.Fprintf(w, "  %-20s %d\n", relType, counts[relType])
					}
					if len(mappings) == 0 {
						// Zero is a result too: the job may have judged every pair
						// and found no relationship, so say how to tell which.
						look := fmt.Sprintf("\"crosscodex results summary %s --include-non-viable\" counts the pairs synthesis "+
							"rejected, and \"--stage analyzer\" the analyzer's verdicts before synthesis", jobID)
						if req.GetStage() == pb.MappingStage_MAPPING_STAGE_ANALYZER {
							look = fmt.Sprintf("\"crosscodex results candidates %s\" lists the pairs the job compared", jobID)
						}
						fmt.Fprintf(w, "\nNo mappings. Either the job found no relationship between these catalogs' controls, or it ran "+
							"without the relationship analyzer: \"crosscodex run status %s\" lists the analyzers it ran and how many "+
							"pairs each judged. To see what was judged and left out, %s.\n", jobID, look)
					}
				},
				map[string]any{
					"job_id":        jobID,
					"stage":         stage,
					"total":         len(mappings),
					"by_type":       counts,
					"mapping_count": len(mappings),
					// A strict count must not read as the full one.
					"exclude_rejected": req.GetExcludeRejected(),
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "crosscodex results summary <job-id>",
		usage: "crosscodex results summary <job-id> [--stage synthesized|analyzer] [--type <type>]... [--control <id>] [--min-confidence <0-1>] [--include-non-viable] [--exclude-rejected]",
		examples: []string{
			"crosscodex results summary abc123",
			"crosscodex results sum abc123 --stage analyzer --type equivalent",
		},
	})
	addMappingFlags(cmd)
	// Shared with export, where it lists vetoed pairs; summary refuses it
	// (errSummaryIncludeVetoed), so its help does not offer it.
	if err := cmd.Flags().MarkHidden("include-vetoed"); err != nil {
		panic(err)
	}

	return cmd
}

// mappingStages maps the --stage flag values to the API enum.
var mappingStages = map[string]pb.MappingStage{
	"synthesized": pb.MappingStage_MAPPING_STAGE_SYNTHESIZED,
	"analyzer":    pb.MappingStage_MAPPING_STAGE_ANALYZER,
}

// mappingPageSize is the server's maximum page size; the CLI always reads
// whole result sets, so it asks for the largest pages allowed.
const mappingPageSize = 1000

const relationshipTypePrefix = "RELATIONSHIP_TYPE_"

// addMappingFlags registers the mapping filter flags shared by summary and
// export.
func addMappingFlags(cmd *cobra.Command) {
	cmd.Flags().String("stage", "synthesized", "mapping stage to read: synthesized or analyzer")
	cmd.Flags().Float64("min-confidence", 0, "only mappings with confidence >= this value (0 to 1)")
	cmd.Flags().StringSlice("type", nil, "only these relationship types (repeatable, case-insensitive)")
	cmd.Flags().String("control", "", "only mappings whose source or target is this control: its full ID (<catalog-id>/<identifier>) or its identifier alone, if only one of the job's catalogs has it")
	cmd.Flags().Bool("include-non-viable", false, "include pairs synthesis filtered out (synthesized stage only)")
	cmd.Flags().Bool("include-vetoed", false, "include pairs the critique stage vetoed, with its votes and reasons (analyzer stage only)")
	cmd.Flags().Bool("exclude-rejected", false, "leave out pairs the critique rejected but did not veto (analysis.critique.veto off), for the strict view (analyzer stage only)")
}

// errSummaryIncludeVetoed refuses --include-vetoed on summary: a vetoed pair
// is not a mapping, so counting it would overstate the job's mappings.
var errSummaryIncludeVetoed = errors.New("--include-vetoed lists vetoed pairs in `results export --stage analyzer`; summary counts only mappings, so drop the flag")

// mappingRequestFromFlags validates the shared mapping flags and builds the
// request, so mistakes surface here with guidance before any network call.
func mappingRequestFromFlags(cmd *cobra.Command, jobID string) (*pb.ListJobMappingsRequest, error) {
	stageName, _ := cmd.Flags().GetString("stage")
	stage, ok := mappingStages[strings.ToLower(stageName)]
	if !ok {
		return nil, fmt.Errorf("invalid --stage %q: use one of synthesized, analyzer", stageName)
	}

	minConfidence, _ := cmd.Flags().GetFloat64("min-confidence")
	if !(minConfidence >= 0 && minConfidence <= 1) {
		return nil, fmt.Errorf("invalid --min-confidence %v: use a value between 0 and 1", minConfidence)
	}

	includeNonViable, _ := cmd.Flags().GetBool("include-non-viable")
	if includeNonViable && stage != pb.MappingStage_MAPPING_STAGE_SYNTHESIZED {
		return nil, fmt.Errorf("--include-non-viable only applies to the synthesized stage: analyzer mappings have no viability, so drop the flag or use --stage synthesized")
	}

	includeVetoed, _ := cmd.Flags().GetBool("include-vetoed")
	if includeVetoed && stage != pb.MappingStage_MAPPING_STAGE_ANALYZER {
		return nil, fmt.Errorf("--include-vetoed only applies to the analyzer stage: synthesis never receives vetoed pairs, so add --stage analyzer or drop the flag")
	}

	excludeRejected, _ := cmd.Flags().GetBool("exclude-rejected")
	if excludeRejected && stage != pb.MappingStage_MAPPING_STAGE_ANALYZER {
		return nil, fmt.Errorf("--exclude-rejected only applies to the analyzer stage: synthesized mappings are listed without their critique, so add --stage analyzer or drop the flag")
	}

	typeNames, _ := cmd.Flags().GetStringSlice("type")
	types := make([]pb.RelationshipType, 0, len(typeNames))
	for _, name := range typeNames {
		t, err := parseRelationshipType("--type", name)
		if err != nil {
			return nil, err
		}
		types = append(types, t)
	}

	controlID, _ := cmd.Flags().GetString("control")
	controlID = strings.TrimSpace(controlID)
	return &pb.ListJobMappingsRequest{
		JobId:             jobID,
		Stage:             stage,
		MinConfidence:     float32(minConfidence),
		IncludeNonViable:  includeNonViable,
		IncludeVetoed:     includeVetoed,
		ExcludeRejected:   excludeRejected,
		RelationshipTypes: types,
		ControlId:         controlID,
	}, nil
}

// parseRelationshipType accepts a relationship type with or without the
// RELATIONSHIP_TYPE_ prefix, in any case. UNSPECIFIED is not a filter.
func parseRelationshipType(flag, name string) (pb.RelationshipType, error) {
	full := strings.ToUpper(strings.TrimSpace(name))
	if !strings.HasPrefix(full, relationshipTypePrefix) {
		full = relationshipTypePrefix + full
	}
	if v, ok := pb.RelationshipType_value[full]; ok && v != int32(pb.RelationshipType_RELATIONSHIP_TYPE_UNSPECIFIED) {
		return pb.RelationshipType(v), nil
	}

	valid := make([]string, 0, len(pb.RelationshipType_name))
	for v, n := range pb.RelationshipType_name {
		if v != int32(pb.RelationshipType_RELATIONSHIP_TYPE_UNSPECIFIED) {
			valid = append(valid, strings.ToLower(strings.TrimPrefix(n, relationshipTypePrefix)))
		}
	}
	slices.Sort(valid)
	return 0, fmt.Errorf("invalid %s %q: use one of %s", flag, name, strings.Join(valid, ", "))
}

// listAllMappings reads every page of the request's result set and returns
// the mappings and the job's analysis, which the server sends on every page;
// the first page's is kept. It mutates req.Pagination to walk the page
// tokens.
func listAllMappings(ctx context.Context, client crosscodexv1connect.GatewayServiceClient, req *pb.ListJobMappingsRequest) ([]*pb.ControlMapping, *pb.JobAnalysis, error) {
	var all []*pb.ControlMapping
	var analysis *pb.JobAnalysis
	pageToken := ""
	seen := map[string]bool{}
	for {
		req.Pagination = &pb.Pagination{PageSize: mappingPageSize, PageToken: pageToken}
		resp, err := client.ListJobMappings(ctx, connectrpc.NewRequest(req))
		if err != nil {
			return nil, nil, fmt.Errorf("list mappings for job %s: %w", req.GetJobId(), err)
		}
		all = append(all, resp.Msg.GetMappings()...)
		if analysis == nil {
			analysis = resp.Msg.GetAnalysis()
		}
		seen[pageToken] = true
		pageToken = resp.Msg.GetPageInfo().GetNextPageToken()
		if pageToken == "" {
			return all, analysis, nil
		}
		if seen[pageToken] {
			return nil, nil, fmt.Errorf("list mappings for job %s: server returned page token %q again; stopping to avoid an endless loop. Report this as a crosscodexd bug", req.GetJobId(), pageToken)
		}
	}
}

// analysisColumns are the job-level CSV columns export appends to every row:
// the job's catalogs and direction (ListJobMappingsResponse.analysis), not
// the row's own.
var analysisColumns = []string{
	"job_source_catalog_id", "job_source_catalog_name", "job_source_catalog_version",
	"job_target_catalog_id", "job_target_catalog_name", "job_target_catalog_version", "job_bidirectional",
	"job_source_catalog_snapshot", "job_target_catalog_snapshot",
}

// analysisValues returns a's values for analysisColumns: all empty when the
// response carries no analysis. Catalog IDs, names and versions are
// uploader- or OSCAL-controlled, so each goes through csvCell.
func analysisValues(a *pb.JobAnalysis) []string {
	if a == nil {
		return make([]string, len(analysisColumns))
	}
	s, t := a.GetSourceCatalog(), a.GetTargetCatalog()
	return []string{
		csvCell(s.GetCatalogId()), csvCell(s.GetName()), csvCell(s.GetVersion()),
		csvCell(t.GetCatalogId()), csvCell(t.GetName()), csvCell(t.GetVersion()),
		strconv.FormatBool(a.GetBidirectional()),
		strconv.FormatBool(s.GetSnapshot()), strconv.FormatBool(t.GetSnapshot()),
	}
}

// critiqueCell renders a mapping's critique for the CSV critique column:
// "<outcome>: <u> upheld, <r> rejected, <f> failed; <reason> | ...", or "" for
// a mapping without one. The reasons are model output, so the cell goes
// through csvCellUpTo, uncapped: the server already bounds each reason.
func critiqueCell(c *pb.MappingCritique) string {
	if c == nil {
		return ""
	}
	cell := fmt.Sprintf("%s: %d upheld, %d rejected, %d failed", c.GetOutcome(), c.GetUpheld(), c.GetRejected(), c.GetFailed())
	if reasons := c.GetReasons(); len(reasons) > 0 {
		cell += "; " + strings.Join(reasons, " | ")
	}
	return csvCellUpTo(cell, math.MaxInt)
}

// cleaningIDWidth is how many characters of a finding or determination ID the
// human output shows; JSON and CSV carry the state, JSON the whole ID.
const cleaningIDWidth = 12

// cleaningLabel renders a mapping's cleaning state for people:
// "retired: finding 1a2b3c4d5e6f", or "" for a mapping nothing changed. Every
// field is server-sourced, so each goes through untrusted; the ID is cut by
// characters, not bytes, so a multibyte rune is never split.
func cleaningLabel(c *pb.MappingCleaning) string {
	if c == nil {
		return ""
	}
	id := []rune(untrusted(c.GetRefId()))
	if len(id) > cleaningIDWidth {
		id = id[:cleaningIDWidth]
	}
	return fmt.Sprintf("%s: %s %s", untrusted(c.GetState()), untrusted(c.GetSource()), string(id))
}

// csvCell makes an uploader-derived value safe as a CSV cell. CSV is often
// read on a terminal, so terminal escapes and bidi overrides are removed (line
// breaks and script joiners are kept); a spreadsheet runs
// a cell starting with = + - @ (or tab or CR, which cleaning already trims)
// as a formula (CWE-1236), so such a value gets a leading single quote.
// Server-generated cells (mapping IDs, numbers, enums) do not need it.
func csvCell(s string) string {
	return csvCellUpTo(s, maxUntrustedDisplayBytes)
}

// csvCellUpTo is csvCell with the cleaned value capped at maxBytes, for
// cells whose full text matters (a crosswalk's control statements).
func csvCellUpTo(s string, maxBytes int) string {
	s = intanalyzer.CleanExport(s, maxBytes)
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// openOutput returns the writer for --output: the file at path, created or
// truncated, or the command's stdout when path is empty. The returned close
// function must be deferred with a pointer to the command's named error
// result; it joins a close error into it, since a failed close can mean the
// file was not fully written.
func openOutput(cmd *cobra.Command, path string) (io.Writer, func(err *error), error) {
	if path == "" {
		return cmd.OutOrStdout(), func(*error) {}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create output file: %w", err)
	}
	return f, func(runErr *error) {
		if closeErr := f.Close(); closeErr != nil {
			*runErr = errors.Join(*runErr, fmt.Errorf("close output file %s: %w", path, closeErr))
		}
	}, nil
}

// formatOSCALMapping is the --format value that exports a job as an OSCAL
// mapping collection.
const formatOSCALMapping = "oscal-mapping"

// exportFormats lists the --format values export accepts. Candidates accepts
// all but formatOSCALMapping.
var exportFormats = []string{"json", "csv", formatOSCALMapping}

// cleaningRetired is the cleaning state of a mapping an OSCAL export drops.
const cleaningRetired = "retired"

// oscalMappingRefusal is the error for --include-<flag> with oscal-mapping.
func oscalMappingRefusal(flag string) error {
	return fmt.Errorf("--%s lists pairs that are not mappings, and an OSCAL mapping asserts every pair it contains; export --format json to see them", flag)
}

// oscalMappingFilters lists the filters the user set, as the provenance
// props that record them: stage always, the rest only when set. Values are
// formatted deterministically so an auditor can reproduce them.
func oscalMappingFilters(req *pb.ListJobMappingsRequest, stage string) []oscal.Prop {
	filters := []oscal.Prop{{Name: "stage", Value: stage}}
	if c := req.GetMinConfidence(); c > 0 {
		filters = append(filters, oscal.Prop{Name: "min-confidence", Value: strconv.FormatFloat(float64(c), 'f', -1, 32)})
	}
	for _, t := range req.GetRelationshipTypes() {
		filters = append(filters, oscal.Prop{Name: "type", Value: strings.TrimPrefix(t.String(), relationshipTypePrefix)})
	}
	if c := req.GetControlId(); c != "" {
		filters = append(filters, oscal.Prop{Name: "control", Value: c})
	}
	if req.GetExcludeRejected() {
		filters = append(filters, oscal.Prop{Name: "exclude-rejected", Value: "true"})
	}
	return filters
}

// exportableJob refuses a job whose results an OSCAL mapping cannot state
// (not completed, undated, or with no recorded model) and returns what the
// export needs from it. It runs before the mappings are listed, so a job that
// completes mid-export cannot have partial rows exported as a finished job.
func exportableJob(job *pb.PipelineJob) (time.Time, []oscal.ExportModel, error) {
	id := job.GetJobId()
	if job.GetStatus() != pb.JobStatus_JOB_STATUS_COMPLETED {
		return time.Time{}, nil, fmt.Errorf("job %s is %s; an OSCAL mapping states a finished job's results. Wait for it to complete, or export --format json for partial results.", id, formatJobStatus(job.GetStatus())) //nolint:staticcheck // ST1005: the refusal copy is specified verbatim, with its final sentence
	}

	var completedAt time.Time
	for _, st := range job.GetStages() {
		if t := st.GetCompletedAt(); t != nil && t.AsTime().After(completedAt) {
			completedAt = t.AsTime()
		}
	}
	if completedAt.IsZero() {
		return time.Time{}, nil, fmt.Errorf("job %s records no stage completion time, so the export cannot date its results; export --format json instead", id)
	}

	var models []oscal.ExportModel
	for _, st := range job.GetStages() {
		for _, m := range st.GetPanel().GetModels() {
			model := oscal.ExportModel{Alias: m.GetAlias(), Observed: m.GetObservedModel()}
			if model.Observed != "" && !slices.ContainsFunc(models, func(have oscal.ExportModel) bool {
				return have.Alias == model.Alias && have.Observed == model.Observed
			}) {
				models = append(models, model)
			}
		}
	}
	// The result cache, where the job used one, knows each model's revision.
	for i, model := range models {
		for _, summary := range job.GetCacheSummaries() {
			for _, cached := range summary.GetModels() {
				if cached.GetAlias() == model.Alias && cached.GetObservedModel() == model.Observed && cached.GetRevision() != "" {
					models[i].Revision = cached.GetRevision()
				}
			}
		}
	}
	if len(models) == 0 {
		return time.Time{}, nil, fmt.Errorf("job %s records no model for its analyzers, so the export cannot name what produced these mappings; export --format json instead", id)
	}

	return completedAt, models, nil
}

// toMappingExport is the only conversion from the API's job and mappings to
// oscal.MappingExport. It refuses, naming the job, a job that is not
// completed, records no stage completion time or records no panel model; retired
// mappings are left out. Relationship and catalog conflicts are left to
// oscal.BuildMappingCollection.
func toMappingExport(job *pb.PipelineJob, analysis *pb.JobAnalysis, mappings []*pb.ControlMapping, stage string, filters []oscal.Prop) (oscal.MappingExport, error) {
	id := job.GetJobId()
	completedAt, models, err := exportableJob(job)
	if err != nil {
		return oscal.MappingExport{}, err
	}

	rows := make([]oscal.ExportMapping, 0, len(mappings))
	for _, m := range mappings {
		if m.GetCleaning().GetState() == cleaningRetired {
			continue
		}
		rows = append(rows, oscal.ExportMapping{
			MappingID:       m.GetMappingId(),
			SourceControlID: m.GetSourceControlId(),
			TargetControlID: m.GetTargetControlId(),
			Relationship:    strings.TrimPrefix(m.GetRelationshipType().String(), relationshipTypePrefix),
			Confidence:      float64(m.GetConfidence()),
			CleaningState:   m.GetCleaning().GetState(),
			CritiqueOutcome: m.GetCritique().GetOutcome(),
		})
	}
	return oscal.MappingExport{
		JobID:       id,
		Stage:       stage,
		Filters:     filters,
		CompletedAt: completedAt,
		Source:      exportCatalog(analysis.GetSourceCatalog()),
		Target:      exportCatalog(analysis.GetTargetCatalog()),
		Models:      models,
		Mappings:    rows,
	}, nil
}

func exportCatalog(c *pb.CatalogSummary) oscal.ExportCatalog {
	return oscal.ExportCatalog{ID: c.GetCatalogId(), Name: c.GetName(), Version: c.GetVersion(), VersionDisplay: c.GetVersionDisplay()}
}

func newResultsExportCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "export <job-id>",
		Aliases: []string{"dump"},
		Short:   "Export mappings to JSON, CSV or an OSCAL mapping collection",
		Long: `Export a job's control mappings to JSON, CSV or OSCAL mapping format.

JSON wraps the mappings with the job's source and target catalogs (ID, name,
version) and direction under "analysis". For a version of a catalog document,
versionDisplay is "slug @ label (date · hash)" and supersedesCatalogId the
version it superseded; both are empty otherwise. Names and versions are the
ones the job recorded when it was created ("snapshot": true); a job created
before those records shows the catalogs' current ones ("snapshot": false). CSV
repeats them on every row in the job_source_catalog_*, job_target_catalog_*
and job_bidirectional columns, with job_source_catalog_snapshot and
job_target_catalog_snapshot saying which kind of label each side has: they
describe the job, so in a bidirectional job a row's source control can
belong to the job's target catalog. A CSV cell from a catalog
(control and catalog IDs, names, versions) that would start with = + - or @
gets a leading single quote, so a spreadsheet does not run it as a formula.
With --stage analyzer, which has no viability, JSON omits viabilityScore and
isViable and CSV leaves viability_score and is_viable empty.

With --stage analyzer, when the job ran the critique stage, JSON carries each
mapping's critique (outcome, vetoed, upheld, rejected, failed, reasons). The
outcome is upheld, split, rejected (enough critics rejected it, but
analysis.critique.veto was off, so it is kept and flagged), vetoed or failed.
Its CSV has a critique column ("rejected: 1 upheld, 2 rejected,
0 failed; <reasons>"; empty for a mapping the critique did not review).

When cleaning or a reviewer's determination changed a mapping, JSON carries a
cleaning object (state retired, restored or stale; source finding or
determination; refId; changedAt; graphApplied), and CSV ends with a
cleaning_state column holding the state. Both are absent or empty for a
mapping nothing changed.

Vetoed pairs are not mappings and are left out; with --include-vetoed they
are listed too. With
--stage analyzer --exclude-rejected, rejected pairs are left out, for the
strict view of a job run with veto off. The reasons are the critics' own
words.

--format oscal-mapping writes an OSCAL 1.2.3 mapping collection of the job's
mappings, marked draft: unreviewed machine output. It needs a completed job
that recorded the models its analyzer panels ran, leaves out retired mappings, and records the filters you set as
provenance. It refuses --include-vetoed and --include-non-viable, because
OSCAL asserts every pair it contains; use --format json for those. Nothing
is written to --output unless the whole document is valid.`,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			jobID := args[0]
			format, _ := cmd.Flags().GetString("format")
			outputFile, _ := cmd.Flags().GetString("output")

			if !slices.Contains(exportFormats, format) {
				return fmt.Errorf("invalid --format %q: use one of %s", format, strings.Join(exportFormats, ", "))
			}
			if format == formatOSCALMapping {
				for _, flag := range []string{"include-vetoed", "include-non-viable"} {
					if set, _ := cmd.Flags().GetBool(flag); set {
						return oscalMappingRefusal(flag)
					}
				}
			}

			req, err := mappingRequestFromFlags(cmd, jobID)
			if err != nil {
				return err
			}
			// The job is checked before its mappings are listed: a job that is
			// not yet complete must never have partial rows exported.
			var job *pb.PipelineJob
			if format == formatOSCALMapping {
				resp, err := state.client.GetJob(cmd.Context(), connectrpc.NewRequest(&pb.GetJobRequest{JobId: jobID, IncludeCacheSummaries: true}))
				if err != nil {
					return fmt.Errorf("get job %s: %w", jobID, err)
				}
				job = resp.Msg.GetJob()
				if _, _, err := exportableJob(job); err != nil {
					return err
				}
			}
			mappings, analysis, err := listAllMappings(cmd.Context(), state.client, req)
			if err != nil {
				return err
			}
			// Build the whole document before opening --output, so a refusal
			// never creates or truncates the file.
			var oscalDoc []byte
			if format == formatOSCALMapping {
				stage := strings.ToLower(strings.TrimPrefix(req.GetStage().String(), "MAPPING_STAGE_"))
				export, err := toMappingExport(job, analysis, mappings, stage, oscalMappingFilters(req, stage))
				if err != nil {
					return err
				}
				if oscalDoc, err = oscal.BuildMappingCollection(export); err != nil {
					return err
				}
			}
			// Analyzer mappings have no viability; the server's zero values
			// are not a verdict, so they are left out.
			noViability := req.GetStage() == pb.MappingStage_MAPPING_STAGE_ANALYZER

			out, closeOutput, err := openOutput(cmd, outputFile)
			if err != nil {
				return err
			}
			defer closeOutput(&err)

			switch format {
			case formatOSCALMapping:
				if _, err := out.Write(oscalDoc); err != nil {
					return fmt.Errorf("write OSCAL mapping: %w", err)
				}
				return nil
			case "json":
				// encoding/json would print enums as numbers and drop false and
				// zero fields; protojson with EmitUnpopulated keeps every field
				// and the enum names. Fields that are not a verdict are then
				// dropped: viability on the analyzer stage, and the critique of
				// a mapping the critique did not review (null would read as one), and likewise
				// the cleaning of a mapping nothing changed.
				raw := make([]json.RawMessage, len(mappings))
				for i, m := range mappings {
					b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(m)
					if err != nil {
						return fmt.Errorf("encode mapping %s as JSON: %w", m.GetMappingId(), err)
					}
					var drop []string
					if noViability {
						drop = append(drop, "viabilityScore", "isViable")
					}
					if m.GetCritique() == nil {
						drop = append(drop, "critique")
					}
					if m.GetCleaning() == nil {
						drop = append(drop, "cleaning")
					}
					if len(drop) > 0 {
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(b, &fields); err != nil {
							return fmt.Errorf("encode mapping %s as JSON: %w", m.GetMappingId(), err)
						}
						for _, f := range drop {
							delete(fields, f)
						}
						if b, err = json.Marshal(fields); err != nil {
							return fmt.Errorf("encode mapping %s as JSON: %w", m.GetMappingId(), err)
						}
					}
					raw[i] = b
				}
				// null when the response carries no analysis. JSON keeps the
				// stored names; the encoder escapes their control characters.
				analysisJSON := json.RawMessage("null")
				if analysis != nil {
					b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(analysis)
					if err != nil {
						return fmt.Errorf("encode the analysis of job %s as JSON: %w", jobID, err)
					}
					analysisJSON = b
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"job_id":   jobID,
					"analysis": analysisJSON,
					"mappings": raw,
				})
			case "csv":
				w := csv.NewWriter(out)
				defer w.Flush()

				// The analyzer stage carries each mapping's critique, so its
				// CSV has a critique column; after the others, so they
				// stay where scripts expect them. The synthesized listing has
				// no critique and no such column.
				header := []string{"mapping_id", "source_control_id", "target_control_id", "relationship_type", "confidence", "viability_score", "is_viable"}
				withCritique := req.GetStage() == pb.MappingStage_MAPPING_STAGE_ANALYZER
				header = append(header, analysisColumns...)
				if withCritique {
					header = append(header, "critique")
				}
				// cleaning_state is last of all: empty for a mapping nothing changed.
				header = append(header, "cleaning_state")
				if err := w.Write(header); err != nil {
					return fmt.Errorf("write CSV header: %w", err)
				}
				jobValues := analysisValues(analysis)
				for _, m := range mappings {
					viabilityScore, isViable := "", ""
					if !noViability {
						viabilityScore, isViable = fmt.Sprintf("%.3f", m.GetViabilityScore()), fmt.Sprintf("%t", m.GetIsViable())
					}
					row := []string{
						m.GetMappingId(),
						csvCell(m.GetSourceControlId()),
						csvCell(m.GetTargetControlId()),
						m.GetRelationshipType().String(),
						fmt.Sprintf("%.3f", m.GetConfidence()),
						viabilityScore,
						isViable,
					}
					row = append(row, jobValues...)
					if withCritique {
						row = append(row, critiqueCell(m.GetCritique()))
					}
					row = append(row, csvCell(m.GetCleaning().GetState()))
					if err := w.Write(row); err != nil {
						return fmt.Errorf("write CSV row: %w", err)
					}
				}
				w.Flush()
				if err := w.Error(); err != nil {
					return fmt.Errorf("write CSV: %w", err)
				}
				return nil
			default:
				return fmt.Errorf("unsupported format %q: use one of %s", format, strings.Join(exportFormats, ", "))
			}
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "crosscodex results export <job-id>",
		usage: "crosscodex results export <job-id> [--format json|csv|oscal-mapping] [--output file] [--stage synthesized|analyzer] [--type <type>]... [--control <id>] [--min-confidence <0-1>] [--include-non-viable] [--include-vetoed] [--exclude-rejected]",
		examples: []string{
			"crosscodex results export abc123",
			"crosscodex results export abc123 --format csv --output mappings.csv",
			"crosscodex results export abc123 --format oscal-mapping --output mappings.oscal.json",
		},
	})

	cmd.Flags().String("format", "json", "output format (json, csv or oscal-mapping)")
	cmd.Flags().String("output", "", "output file path (default: stdout)")
	addMappingFlags(cmd)

	return cmd
}

// listAllCandidates reads every page of a job's relationship candidates and
// the job's analysis, which the server sends on every page; the first page's
// is kept. It mutates req.Pagination to walk the page tokens.
func listAllCandidates(ctx context.Context, client crosscodexv1connect.GatewayServiceClient, req *pb.ListJobCandidatesRequest) ([]*pb.RelationshipCandidate, *pb.JobAnalysis, error) {
	var all []*pb.RelationshipCandidate
	var analysis *pb.JobAnalysis
	pageToken := ""
	seen := map[string]bool{}
	for {
		req.Pagination = &pb.Pagination{PageSize: mappingPageSize, PageToken: pageToken}
		resp, err := client.ListJobCandidates(ctx, connectrpc.NewRequest(req))
		if err != nil {
			return nil, nil, fmt.Errorf("list candidates for job %s: %w", req.GetJobId(), err)
		}
		all = append(all, resp.Msg.GetCandidates()...)
		if analysis == nil {
			analysis = resp.Msg.GetAnalysis()
		}
		seen[pageToken] = true
		pageToken = resp.Msg.GetPageInfo().GetNextPageToken()
		if pageToken == "" {
			return all, analysis, nil
		}
		if seen[pageToken] {
			return nil, nil, fmt.Errorf("list candidates for job %s: server returned page token %q again; stopping to avoid an endless loop. Report this as a crosscodexd bug", req.GetJobId(), pageToken)
		}
	}
}

func newResultsCandidatesCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "candidates <job-id>",
		Short: "Export the pairs candidate generation proposed, to JSON or CSV",
		Long: `Export every source-target pair candidate generation proposed to the
relationship analyzer for a completed job, whether or not the analyzer later
mapped it. Use it to check how well candidate generation covers a crosswalk.

similarity_score is the embedding cosine similarity on a 0 to 100 scale; it is
0 when no embedding exists for the pair. Contributions list one entry per
generator that proposed the pair, with the generator's own score and the
weight rank fusion gave it. They are empty unless the candidate strategy is
rank fusion, so with another strategy JSON shows "contributions": [] and the
CSV generators column is empty.

JSON wraps the candidates with the job's source and target catalogs and
direction under "analysis", as results export does. CSV has the columns
source_control_id, target_control_id, similarity_score and generators, where
generators joins the proposing generators with ";". A CSV control ID that
would start with = + - or @ gets a leading single quote, so a spreadsheet does
not run it as a formula.`,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			jobID := args[0]
			format, _ := cmd.Flags().GetString("format")
			outputFile, _ := cmd.Flags().GetString("output")
			controlID, _ := cmd.Flags().GetString("control")
			controlID = strings.TrimSpace(controlID)

			if format == formatOSCALMapping {
				return errors.New("candidates are not mappings, so they have no OSCAL mapping form; use --format json or csv")
			}
			if !slices.Contains(exportFormats, format) {
				return fmt.Errorf("invalid --format %q: use one of json, csv", format)
			}

			candidates, analysis, err := listAllCandidates(cmd.Context(), state.client, &pb.ListJobCandidatesRequest{JobId: jobID, ControlId: controlID})
			if err != nil {
				return err
			}

			out, closeOutput, err := openOutput(cmd, outputFile)
			if err != nil {
				return err
			}
			defer closeOutput(&err)

			if format == "csv" {
				w := csv.NewWriter(out)
				defer w.Flush()

				if err := w.Write([]string{"source_control_id", "target_control_id", "similarity_score", "generators"}); err != nil {
					return fmt.Errorf("write CSV header: %w", err)
				}
				for _, c := range candidates {
					generators := make([]string, len(c.GetContributions()))
					for i, contribution := range c.GetContributions() {
						generators[i] = contribution.GetGenerator()
					}
					if err := w.Write([]string{
						csvCell(c.GetSourceControlId()),
						csvCell(c.GetTargetControlId()),
						fmt.Sprintf("%.3f", c.GetSimilarityScore()),
						strings.Join(generators, ";"),
					}); err != nil {
						return fmt.Errorf("write CSV row: %w", err)
					}
				}
				w.Flush()
				if err := w.Error(); err != nil {
					return fmt.Errorf("write CSV: %w", err)
				}
				return nil
			}

			// protojson with EmitUnpopulated keeps zero scores and empty
			// contributions that encoding/json would drop.
			raw := make([]json.RawMessage, len(candidates))
			for i, c := range candidates {
				b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(c)
				if err != nil {
					return fmt.Errorf("encode candidate %s -> %s as JSON: %w", c.GetSourceControlId(), c.GetTargetControlId(), err)
				}
				raw[i] = b
			}
			analysisJSON := json.RawMessage("null")
			if analysis != nil {
				b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(analysis)
				if err != nil {
					return fmt.Errorf("encode the analysis of job %s as JSON: %w", jobID, err)
				}
				analysisJSON = b
			}
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{
				"job_id":     jobID,
				"analysis":   analysisJSON,
				"candidates": raw,
			})
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "crosscodex results candidates <job-id>",
		usage: "crosscodex results candidates <job-id> [--format json|csv] [--output file] [--control <id>]",
		examples: []string{
			"crosscodex results candidates abc123",
			"crosscodex results candidates abc123 --format csv --output candidates.csv",
			"crosscodex results candidates abc123 --control AC-1",
		},
	})

	cmd.Flags().String("format", "json", "output format (json or csv)")
	cmd.Flags().String("output", "", "output file path (default: stdout)")
	cmd.Flags().String("control", "", "only candidates whose source or target is this control: its full ID (<catalog-id>/<identifier>) or its identifier alone, if only one of the job's catalogs has it")

	return cmd
}

// maxQueryCellBytes caps one cell of a query result on a terminal. A node
// with many properties is long; --json returns every value in full.
const maxQueryCellBytes = 1000

// printQueryRows prints one tab-aligned line per row and a row count. The
// response carries no column names, so there is no header. Values come from
// the graph, which holds uploaded text, so every cell is cleaned for one
// terminal line.
func printQueryRows(w io.Writer, rows []*pb.GraphRow) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "No rows")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		cells := make([]string, len(row.GetValues()))
		for i, v := range row.GetValues() {
			cells[i] = intanalyzer.CleanDisplay(graphValueText(v), maxQueryCellBytes)
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(w, "Error flushing output: %v\n", err)
	}
	noun := "rows"
	if len(rows) == 1 {
		noun = "row"
	}
	fmt.Fprintf(w, "%d %s\n", len(rows), noun)
}

// graphValueText renders one query value in Cypher-like form: a node as
// (id:Label {k: v}), an edge as (source)-[id:LABEL {k: v}]->(target), and an
// unset value as null. Properties are sorted so the output is stable. The
// text is not yet safe for a terminal; the caller cleans it.
func graphValueText(v *pb.GraphValue) string {
	switch x := v.GetValue().(type) {
	case *pb.GraphValue_Node:
		n := x.Node
		return fmt.Sprintf("(%s:%s%s)", n.GetNodeId(), n.GetLabel(), propertiesText(n.GetProperties()))
	case *pb.GraphValue_Edge:
		e := x.Edge
		return fmt.Sprintf("(%s)-[%s:%s%s]->(%s)", e.GetSourceNodeId(), e.GetEdgeId(), e.GetLabel(), propertiesText(e.GetProperties()), e.GetTargetNodeId())
	case *pb.GraphValue_Scalar:
		return x.Scalar
	case *pb.GraphValue_Integer:
		return strconv.FormatInt(x.Integer, 10)
	case *pb.GraphValue_FloatVal:
		return strconv.FormatFloat(x.FloatVal, 'g', -1, 64)
	case *pb.GraphValue_Boolean:
		return strconv.FormatBool(x.Boolean)
	default:
		return "null"
	}
}

// propertiesText renders properties as " {k: v, ...}" in key order, or "" for none.
func propertiesText(props map[string]string) string {
	if len(props) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(props))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		pairs = append(pairs, k+": "+props[k])
	}
	return " {" + strings.Join(pairs, ", ") + "}"
}

func newResultsQueryCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "query <cypher>",
		Short: "Execute a Cypher query against the graph",
		Long: `Execute a read-only Cypher query against the graph database.

A query that writes (CREATE, MERGE, SET, REMOVE, DELETE) is refused with
permission_denied and changes nothing; a syntax error is refused with
invalid_argument.

Text output prints one line per row, with its values separated by spaces, and
the row count. A node prints as (id:Label {property: value}) and an edge as
(source)-[id:LABEL {property: value}]->(target). The result has no column
names. A cell is cut at 1000 bytes and cleaned of control characters; --json
returns every value in full.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cypher := args[0]

			req := &pb.QueryGraphRequest{
				Cypher: cypher,
			}

			resp, err := state.client.QueryGraph(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to query graph: %w", err)
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					printQueryRows(w, resp.Msg.GetResponse().GetRows())
				},
				map[string]any{
					"cypher":  cypher,
					"results": resp.Msg.GetResponse(),
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a cypher query",
		find:  "crosscodex results query <cypher>",
		usage: "crosscodex results query <cypher>",
		examples: []string{
			`crosscodex results query "MATCH (c:Control) RETURN c LIMIT 10"`,
			`crosscodex results query "MATCH (a:Control)-[r:EQUIVALENT]->(b:Control) RETURN a, r, b"`,
		},
	})

	return cmd
}

func newResultsDebugCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "debug <job-id> <control-id|mapping-id>",
		Short: "Show the synthesized mappings of a control, or one mapping by its ID",
		Long: `Show a completed job's synthesized mappings: for a control ID, every mapping
that has the control as source or target; for a mapping ID (the form
semantic-match_<job>_<source>_<target> that vote, determine and export use),
that one mapping.

Each mapping shows its consensus relationship, confidence, viability and any
cleaning state. It does not show per-analyzer contributions: the server leaves
ControlMapping.contributions empty at both stages. To see which generators
proposed a pair, use "crosscodex results candidates <job-id> --control <id>";
for the critique of a pair, "crosscodex results export <job-id> --stage
analyzer". "crosscodex results export <job-id>" lists the mapping and control
IDs of the job. Non-viable mappings are not listed.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			lookup := args[1]

			req := &pb.ListJobMappingsRequest{
				JobId: jobID,
				Stage: pb.MappingStage_MAPPING_STAGE_SYNTHESIZED,
			}
			// The server filter takes control IDs only and refuses an unknown
			// one, so a mapping ID is matched here, whole, as the feedback
			// service does (feedback.MappingID).
			isMapping := strings.HasPrefix(lookup, analyzerresults.SemanticMatchEdgeIDKind+"_")
			subject := "mapping " + untrusted(lookup)
			if !isMapping {
				req.ControlId = lookup
				subject = "control " + untrusted(lookup)
			}
			mappings, _, err := listAllMappings(cmd.Context(), state.client, req)
			if err != nil {
				return err
			}
			if isMapping {
				mappings = slices.DeleteFunc(mappings, func(m *pb.ControlMapping) bool { return m.GetMappingId() != lookup })
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Debug for job %s, %s\n\n", jobID, subject)
					fmt.Fprintf(w, "Found %d mapping(s)\n\n", len(mappings))
					if len(mappings) == 0 {
						fmt.Fprintf(w, "No synthesized mapping of job %s has the control ID or mapping ID %q. "+
							"Run \"crosscodex results export %s\" to list the job's mapping and control IDs "+
							"(non-viable mappings are not listed here).\n", jobID, untrusted(lookup), jobID)
					}
					for _, m := range mappings {
						fmt.Fprintf(w, "Mapping: %s -> %s (%s)\n", m.GetSourceControlId(), m.GetTargetControlId(), m.GetRelationshipType())
						fmt.Fprintf(w, "  Confidence: %.3f, Viability: %.3f, Viable: %t\n", m.GetConfidence(), m.GetViabilityScore(), m.GetIsViable())
						if label := cleaningLabel(m.GetCleaning()); label != "" {
							fmt.Fprintf(w, "  Cleaning: %s\n", label)
						}
						fmt.Fprintln(w)
					}
				},
				map[string]any{
					"job_id":     jobID,
					"control_id": lookup,
					"mappings":   mappings,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(2), argGuide{
		noun:  "a job-id and a control-id or mapping-id",
		find:  "crosscodex results export <job-id>",
		usage: "crosscodex results debug <job-id> <control-id|mapping-id>",
		examples: []string{
			"crosscodex results debug abc123 ctrl-001",
			"crosscodex results debug abc123 semantic-match_abc123_AC-1_ctrl-001",
		},
	})

	return cmd
}

// reviewFilters maps the --filter names to the queue filter. "contested" is
// the unset filter: the server lists a mapping that is escalated, disputed or
// low-confidence.
var reviewFilters = map[string]pb.ReviewQueueFilter{
	"contested":         pb.ReviewQueueFilter_REVIEW_QUEUE_FILTER_UNSPECIFIED,
	"low-confidence":    pb.ReviewQueueFilter_REVIEW_QUEUE_FILTER_LOW_CONFIDENCE,
	"high-disagreement": pb.ReviewQueueFilter_REVIEW_QUEUE_FILTER_HIGH_DISAGREEMENT,
	"escalated":         pb.ReviewQueueFilter_REVIEW_QUEUE_FILTER_ESCALATED,
	"unvoted":           pb.ReviewQueueFilter_REVIEW_QUEUE_FILTER_UNVOTED,
}

var voteTypes = map[string]pb.VoteType{
	"agree":    pb.VoteType_VOTE_TYPE_AGREE,
	"disagree": pb.VoteType_VOTE_TYPE_DISAGREE,
	"refine":   pb.VoteType_VOTE_TYPE_REFINE,
	"escalate": pb.VoteType_VOTE_TYPE_ESCALATE,
}

// sortedKeys lists a map's keys for an error message.
func sortedKeys[V any](m map[string]V) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), ", ")
}

// untrusted makes a server-sourced string safe to print on one terminal
// line; IDs and statuses come from stored data, not from this CLI.
func untrusted(s string) string { return intanalyzer.CleanDisplay(s, maxUntrustedDisplayBytes) }

// parseEvidence turns repeated key=value flags into the evidence map. A
// repeated key is refused: which value was meant cannot be guessed.
func parseEvidence(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	evidence := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(k) == "" || v == "" {
			return nil, fmt.Errorf("invalid --evidence %q: use key=value with a non-empty key and value, for example --evidence source=audit-2026", pair)
		}
		if _, dup := evidence[k]; dup {
			return nil, fmt.Errorf("invalid --evidence: key %q is given twice. Give each key once", k)
		}
		evidence[k] = v
	}
	return evidence, nil
}

func newResultsReviewCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review <job-id>",
		Short: "List the mappings of a completed job that need review",
		Long: `List the mappings of a completed job that need human review, with their votes.

--filter picks why a mapping is listed (default contested: escalated, highly
disputed or low-confidence). Pages are read with --page-size and --page-token;
the next token is printed under the table. Act on a listed mapping with
"crosscodex results vote" or "crosscodex results determine".`,
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			name, _ := cmd.Flags().GetString("filter")
			filter, ok := reviewFilters[name]
			if !ok {
				return fmt.Errorf("invalid --filter %q: use one of %s", name, sortedKeys(reviewFilters))
			}
			pageSize, _ := cmd.Flags().GetInt32("page-size")
			pageToken, _ := cmd.Flags().GetString("page-token")

			resp, err := state.client.GetReviewQueue(cmd.Context(), connectrpc.NewRequest(&pb.GetReviewQueueRequest{
				JobId:  jobID,
				Filter: filter,
				Options: &pb.ListOptions{
					Pagination: &pb.Pagination{PageSize: pageSize, PageToken: pageToken},
				},
			}))
			if err != nil {
				return fmt.Errorf("failed to get review queue: %w", err)
			}

			if jsonMode(cmd) {
				v, err := protoJSON(resp.Msg)
				if err != nil {
					return err
				}
				return writeJSON(cmd, v)
			}
			writeReviewQueue(cmd.OutOrStdout(), jobID, resp.Msg)
			return nil
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a job-id",
		find:  "the job ID crosscodex run start printed; the job must be completed",
		usage: "crosscodex results review <job-id> [--filter <name>] [--page-size n] [--page-token t]",
		examples: []string{
			"crosscodex results review abc123",
			"crosscodex results review abc123 --filter unvoted --page-size 20",
		},
	})
	cmd.Flags().String("filter", "contested", "why a mapping is listed: "+sortedKeys(reviewFilters))
	cmd.Flags().Int32("page-size", 0, "mappings per page (0 uses the server default; the server refuses sizes it does not allow)")
	cmd.Flags().String("page-token", "", "page token printed by the previous page")

	return cmd
}

func writeReviewQueue(w io.Writer, jobID string, resp *pb.GetReviewQueueResponse) {
	fmt.Fprintf(w, "Review queue for job %s: %d mapping(s) on this page\n\n", untrusted(jobID), len(resp.GetItems()))
	if len(resp.GetItems()) == 0 {
		fmt.Fprintln(w, "No mappings match this filter.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MAPPING\tSOURCE\tTARGET\tTYPE\tCONFIDENCE\tAGREE\tDISAGREE\tREFINE\tESCALATE\tREASON")
	for _, item := range resp.GetItems() {
		m, a := item.GetMapping(), item.GetAggregation()
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.2f\t%d\t%d\t%d\t%d\t%s\n",
			untrusted(m.GetMappingId()), untrusted(m.GetSourceControlId()), untrusted(m.GetTargetControlId()),
			strings.ToLower(strings.TrimPrefix(m.GetRelationshipType().String(), relationshipTypePrefix)), m.GetConfidence(),
			a.GetAgreeCount(), a.GetDisagreeCount(), a.GetRefineCount(), a.GetEscalateCount(),
			strings.ToLower(strings.TrimPrefix(item.GetReason().String(), "REVIEW_QUEUE_FILTER_")))
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(w, "Error flushing output: %v\n", err)
	}
	if next := resp.GetPageInfo().GetNextPageToken(); next != "" {
		fmt.Fprintf(w, "\nMore mappings. Next page: crosscodex results review %s --page-token %s\n", untrusted(jobID), untrusted(next))
	}
}

func newResultsVoteCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vote <job-id> <mapping-id>",
		Short: "Vote on a mapping",
		Long: `Record your vote on one mapping of a completed job.

--vote is agree, disagree, refine or escalate. Use refine with --suggest to
propose a different relationship type (for example EQUIVALENT); the types
are those of "crosscodex results summary". A vote is a signal, not a decision:
it changes the mapping only through the aggregation shown here. To decide a
mapping, use "crosscodex results determine".`,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, _ := cmd.Flags().GetString("vote")
			voteType, ok := voteTypes[name]
			if !ok {
				return fmt.Errorf("--vote is required and must be one of %s, got %q", sortedKeys(voteTypes), name)
			}
			suggest, _ := cmd.Flags().GetString("suggest")
			if suggest != "" && voteType != pb.VoteType_VOTE_TYPE_REFINE {
				return fmt.Errorf("--suggest proposes a different relationship type and only goes with --vote refine, got --vote %s. Nothing was recorded", name)
			}
			if suggest == "" && voteType == pb.VoteType_VOTE_TYPE_REFINE {
				return errors.New("--vote refine needs --suggest <type>: the relationship type you propose instead. Nothing was recorded")
			}
			req := &pb.SubmitVoteRequest{JobId: args[0], MappingId: args[1], VoteType: voteType}
			req.Rationale, _ = cmd.Flags().GetString("rationale")
			if suggest != "" {
				t, err := parseRelationshipType("--suggest", suggest)
				if err != nil {
					return err
				}
				req.SuggestedType = t
			}
			pairs, _ := cmd.Flags().GetStringArray("evidence")
			evidence, err := parseEvidence(pairs)
			if err != nil {
				return err
			}
			req.Evidence = evidence

			resp, err := state.client.SubmitVote(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to submit vote: %w", err)
			}

			if jsonMode(cmd) {
				v, err := protoJSON(resp.Msg)
				if err != nil {
					return err
				}
				return writeJSON(cmd, v)
			}
			a := resp.Msg.GetAggregation()
			fmt.Fprintf(cmd.OutOrStdout(), "Vote: %s\nMapping: %s\nAggregation: agree %d, disagree %d, refine %d, escalate %d (agreement %.2f)\n",
				untrusted(resp.Msg.GetVoteId()), untrusted(args[1]), a.GetAgreeCount(), a.GetDisagreeCount(), a.GetRefineCount(), a.GetEscalateCount(), a.GetAgreementScore())
			if a.GetNeedsEscalation() {
				fmt.Fprintln(cmd.OutOrStdout(), "Needs escalation: yes")
			}
			return nil
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(2), argGuide{
		noun:  "a job-id and mapping-id",
		find:  "crosscodex results review <job-id>",
		usage: "crosscodex results vote <job-id> <mapping-id> --vote agree|disagree|refine|escalate [--suggest <type>] [--rationale <text>] [--evidence k=v]...",
		examples: []string{
			"crosscodex results vote abc123 m-42 --vote agree",
			"crosscodex results vote abc123 m-42 --vote refine --suggest SUBSET_OF --rationale 'target is narrower' --evidence source=audit-2026",
		},
	})
	cmd.Flags().String("vote", "", "agree, disagree, refine or escalate (required)")
	cmd.Flags().String("suggest", "", "relationship type you propose instead (with --vote refine)")
	cmd.Flags().String("rationale", "", "why you vote this way")
	cmd.Flags().StringArray("evidence", nil, "evidence as key=value (repeatable)")

	return cmd
}

func newResultsDetermineCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "determine <job-id> <mapping-id> (--valid | --invalid) --rationale <text>",
		Short: "Record a reviewer's determination on a mapping",
		Long: `Record your final determination on one mapping of a completed job.

--valid keeps the mapping; --invalid rejects it. The determination is
permanent and audited, needs a --rationale, and updates the mapping's edge in
the graph; the status and whether the graph changed are printed. Votes alone
never decide a mapping.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			valid, _ := cmd.Flags().GetBool("valid")
			invalid, _ := cmd.Flags().GetBool("invalid")
			if valid == invalid {
				return errors.New("results determine needs exactly one of --valid or --invalid. Nothing was recorded")
			}
			rationale, _ := cmd.Flags().GetString("rationale")
			if strings.TrimSpace(rationale) == "" {
				return errors.New("results determine needs --rationale: the reason for the determination, kept in the audit record. Nothing was recorded")
			}
			pairs, _ := cmd.Flags().GetStringArray("evidence")
			evidence, err := parseEvidence(pairs)
			if err != nil {
				return err
			}

			resp, err := state.client.RecordDetermination(cmd.Context(), connectrpc.NewRequest(&pb.RecordDeterminationRequest{
				JobId:                  args[0],
				MappingId:              args[1],
				IsValid:                valid,
				DeterminationRationale: rationale,
				Evidence:               evidence,
			}))
			if err != nil {
				return fmt.Errorf("failed to record determination: %w", err)
			}

			if jsonMode(cmd) {
				v, err := protoJSON(resp.Msg)
				if err != nil {
					return err
				}
				return writeJSON(cmd, v)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Determination: %s\nMapping: %s\nStatus: %s\nGraph updated: %t\n",
				untrusted(resp.Msg.GetDeterminationId()), untrusted(args[1]), untrusted(resp.Msg.GetMappingStatus()), resp.Msg.GetGraphUpdated())
			return nil
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(2), argGuide{
		noun:  "a job-id and mapping-id",
		find:  "crosscodex results review <job-id>",
		usage: "crosscodex results determine <job-id> <mapping-id> (--valid | --invalid) --rationale <text> [--evidence k=v]...",
		examples: []string{
			"crosscodex results determine abc123 m-42 --valid --rationale 'confirmed against the source text'",
			"crosscodex results determine abc123 m-42 --invalid --rationale 'different scope' --evidence ticket=SEC-17",
		},
	})
	cmd.Flags().Bool("valid", false, "the mapping is correct")
	cmd.Flags().Bool("invalid", false, "the mapping is wrong")
	cmd.Flags().String("rationale", "", "why (required)")
	cmd.Flags().StringArray("evidence", nil, "evidence as key=value (repeatable)")

	return cmd
}

func newResultsVerifyCmd(_ *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify <bundle-file> --public-key <path> --tenant <tenant> --job-id <job-id>",
		Short: "Verify a job's attestation bundle",
		Long: `Verify the attestation bundle the pipeline stored for one job, offline.

The bundle is the job's bundle.json, stored under the daemon's object
storage as attestation/<job-id>/bundle.json in the tenant's store, which for the
local backend is <storage.objects.base_path>/<tenant>/attestation/<job-id>/bundle.json
and for the s3 backend the object <tenant>/attestation/<job-id>/bundle.json in the
bucket storage.objects.bucket; copy it out of storage first. --public-key is the attestation public key the
pipeline signed with (attestation.public_key_path, or the tenant's override).
--tenant and --job-id name the job the bundle must be for: the pipeline binds
every layout step and link to "job:<tenant>/<job-id>", so a bundle copied or
replayed from another job fails.

Verification checks that the bundle is bound to that job, with one job
config digest throughout (printed, so it can be compared with the job's
stored config), the layout's signature and that it has not expired
(attestation.expiry_duration), every link's signature, that every layout
step has exactly one link, and that every artifact one step consumes has
the digest the step that produced it recorded. It does not read the
database: it proves the bundle is intact and complete, not that the
database still holds the results it attests.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			bundleFile := args[0]
			publicKeyPath, _ := cmd.Flags().GetString("public-key")
			if publicKeyPath == "" {
				return fmt.Errorf("results verify needs --public-key: the attestation public key the pipeline signed " +
					"the bundle with (attestation.public_key_path; deploy/certs/attestation-pub.pem in a deploy/ stack). Nothing was verified")
			}
			tenantID, _ := cmd.Flags().GetString("tenant")
			jobID, _ := cmd.Flags().GetString("job-id")
			if tenantID == "" || jobID == "" {
				return fmt.Errorf("results verify needs --tenant and --job-id: the job the bundle must be for, as in " +
					"its object key attestation/<job-id>/bundle.json in that tenant's object store. A bundle proves nothing about a job it is not bound to. Nothing was verified")
			}

			bundleData, err := os.ReadFile(bundleFile)
			if err != nil {
				return fmt.Errorf("failed to read bundle file: %w", err)
			}
			layout, links, err := attestation.ParseBundle(bundleData)
			if err != nil {
				return fmt.Errorf("%s: %w. Pass a job's bundle, stored at <storage.objects.base_path>/<tenant>/attestation/<job-id>/bundle.json "+
					"for the local backend, or <tenant>/attestation/<job-id>/bundle.json in the storage.objects.bucket bucket for the s3 backend", bundleFile, err)
			}

			gen, err := attestation.NewGenerator(&attestation.FileKeyProvider{PublicKeyPath: publicKeyPath})
			if err != nil {
				return fmt.Errorf("failed to create attestation verifier: %w", err)
			}
			subject := attestation.Artifact{URI: fmt.Sprintf("job:%s/%s", tenantID, jobID)}
			chain, err := gen.VerifyChain(cmd.Context(), layout, links, subject)
			if err != nil {
				switch {
				case errors.Is(err, attestation.ErrUntrustedKey):
					return fmt.Errorf("verification failed for %s: a signature in the bundle was not made by the key in --public-key. "+
						"Either --public-key is not the key that was current when the job ran (for example the deployment's attestation key "+
						"was rotated or regenerated since), or the bundle was altered. Verify with the public key that was current when the job ran. Cause: %w", bundleFile, err)
				case errors.Is(err, attestation.ErrVerificationFailed):
					return fmt.Errorf("verification failed for %s: a signature in the bundle does not match its content under the key in --public-key, "+
						"so the bundle was altered or is damaged. If you are sure it is intact, check that --public-key is the key that was current "+
						"when the job ran (the deployment's attestation key may have been rotated or regenerated since). Cause: %w", bundleFile, err)
				}
				return fmt.Errorf("verification failed for %s: %w", bundleFile, err)
			}
			verified := chain.Layout
			steps := make([]string, len(verified.Steps))
			for i, step := range verified.Steps {
				steps[i] = step.Name
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Bundle file: %s\n", bundleFile)
					fmt.Fprintf(w, "Status: Verified\n")
					fmt.Fprintf(w, "Tenant: %s\n", tenantID)
					fmt.Fprintf(w, "Job: %s\n", jobID)
					fmt.Fprintf(w, "Job config digest: %s\n", chain.Subject.Digest)
					fmt.Fprintf(w, "Steps: %s\n", strings.Join(steps, ", "))
					fmt.Fprintf(w, "Layout expires: %s\n", verified.Expires.Format(time.RFC3339))
				},
				map[string]any{
					"bundle_file":       bundleFile,
					"status":            "verified",
					"tenant":            tenantID,
					"job_id":            jobID,
					"job_config_digest": chain.Subject.Digest,
					"steps":             steps,
					"layout_expires":    verified.Expires.Format(time.RFC3339),
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a bundle file path",
		find:  "copy <storage.objects.base_path>/<tenant>/attestation/<job-id>/bundle.json (local backend) or <tenant>/attestation/<job-id>/bundle.json in the storage.objects.bucket bucket (s3 backend) out of the daemon's object storage",
		usage: "crosscodex results verify <bundle-file> --public-key <path> --tenant <tenant> --job-id <job-id>",
		examples: []string{
			"crosscodex results verify bundle.json --public-key deploy/certs/attestation-pub.pem --tenant default --job-id 0b6e...",
		},
	})

	cmd.Flags().String("public-key", "", "attestation public key PEM the pipeline signed with (required)")
	cmd.Flags().String("tenant", "", "tenant of the job the bundle must be for (required)")
	cmd.Flags().String("job-id", "", "ID of the job the bundle must be for (required)")

	return cmd
}
