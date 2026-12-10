package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"go.opentelemetry.io/otel/attribute"
)

func (s *Service) GetJob(ctx context.Context, req *connect.Request[pb.GetJobRequest]) (*connect.Response[pb.GetJobResponse], error) {
	start := time.Now()
	identity := identityFromContext(ctx)
	if identity == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}

	ctx, endSpan := s.startHandlerSpan(ctx, "GetJob", identity,
		attribute.String("job.id", req.Msg.GetJobId()))
	defer endSpan()

	if req.Msg.GetJobId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("job_id is required"))
	}

	if s.pipeline == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("pipeline backend not configured"))
	}

	tc := buildTenantContext(identity)
	req.Msg.TenantContext = tc

	// Cache summaries cost signed-object reads, so they are read only after
	// the caller is shown to own the job or be an admin: the first read
	// never asks for them, and a second one does when the caller did.
	includeSummaries := req.Msg.GetIncludeCacheSummaries()
	req.Msg.IncludeCacheSummaries = false
	resp, err := s.pipeline.GetJob(ctx, req)
	if err != nil {
		err = s.publicError(ctx, "GetJob", err)
		s.recordMetrics(ctx, "GetJob", start, connect.CodeOf(err))
		return nil, err
	}

	if resp.Msg.GetJob() == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("backend returned nil job"))
	}

	if !authn.IsAdmin(*identity) && resp.Msg.GetJob().GetAudit().GetCreatedBy() != identity.Subject {
		s.recordMetrics(ctx, "GetJob", start, connect.CodeNotFound)
		return nil, connect.NewError(connect.CodeNotFound, JobNotFoundError(req.Msg.GetJobId()))
	}

	if includeSummaries {
		req.Msg.IncludeCacheSummaries = true
		if resp, err = s.pipeline.GetJob(ctx, req); err != nil {
			err = s.publicError(ctx, "GetJob", err)
			s.recordMetrics(ctx, "GetJob", start, connect.CodeOf(err))
			return nil, err
		}
		if resp.Msg.GetJob() == nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("backend returned nil job"))
		}
	}

	s.recordMetrics(ctx, "GetJob", start, connect.Code(0))
	return resp, nil
}

func (s *Service) ListJobs(ctx context.Context, req *connect.Request[pb.ListJobsRequest]) (*connect.Response[pb.ListJobsResponse], error) {
	start := time.Now()
	identity := identityFromContext(ctx)
	if identity == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}

	ctx, endSpan := s.startHandlerSpan(ctx, "ListJobs", identity)
	defer endSpan()

	if s.pipeline == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("pipeline backend not configured"))
	}

	tc := buildTenantContext(identity)
	req.Msg.TenantContext = tc

	resp, err := s.pipeline.ListJobs(ctx, req)
	if err != nil {
		err = s.publicError(ctx, "ListJobs", err)
		s.recordMetrics(ctx, "ListJobs", start, connect.CodeOf(err))
		return nil, err
	}

	if !authn.IsAdmin(*identity) {
		filtered := make([]*pb.PipelineJob, 0, len(resp.Msg.GetJobs()))
		for _, job := range resp.Msg.GetJobs() {
			if job.GetAudit().GetCreatedBy() == identity.Subject {
				filtered = append(filtered, job)
			}
		}
		resp.Msg.Jobs = filtered
	}

	s.recordMetrics(ctx, "ListJobs", start, connect.Code(0))
	return resp, nil
}

func (s *Service) CancelJob(ctx context.Context, req *connect.Request[pb.CancelJobRequest]) (*connect.Response[pb.CancelJobResponse], error) {
	start := time.Now()
	identity := identityFromContext(ctx)
	if identity == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}

	ctx, endSpan := s.startHandlerSpan(ctx, "CancelJob", identity,
		attribute.String("job.id", req.Msg.GetJobId()))
	defer endSpan()

	if req.Msg.GetJobId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("job_id is required"))
	}

	if s.pipeline == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("pipeline backend not configured"))
	}

	tc := buildTenantContext(identity)

	if err := s.authorizeJobOwner(ctx, "CancelJob", start, identity, tc, req.Msg.GetJobId()); err != nil {
		return nil, err
	}

	req.Msg.TenantContext = tc

	resp, err := s.pipeline.CancelJob(ctx, req)
	if err != nil {
		err = s.publicError(ctx, "CancelJob", err)
		s.recordMetrics(ctx, "CancelJob", start, connect.CodeOf(err))
		return nil, err
	}

	s.recordMetrics(ctx, "CancelJob", start, connect.Code(0))
	return resp, nil
}

// RetryJob retries a job the caller owns (an admin may retry any), in the
// caller's tenant. retry_from_failure resumes the job in place; otherwise
// the pipeline starts a new job with the same config. The pipeline's
// refusals (FailedPrecondition) reach the caller with their message.
func (s *Service) RetryJob(ctx context.Context, req *connect.Request[pb.RetryJobRequest]) (*connect.Response[pb.RetryJobResponse], error) {
	start := time.Now()
	identity := identityFromContext(ctx)
	if identity == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}

	ctx, endSpan := s.startHandlerSpan(ctx, "RetryJob", identity,
		attribute.String("job.id", req.Msg.GetJobId()),
		attribute.Bool("job.retry_from_failure", req.Msg.GetRetryFromFailure()))
	defer endSpan()

	if req.Msg.GetJobId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("job_id is required"))
	}

	if s.pipeline == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("pipeline backend not configured"))
	}

	tc := buildTenantContext(identity)

	if err := s.authorizeJobOwner(ctx, "RetryJob", start, identity, tc, req.Msg.GetJobId()); err != nil {
		return nil, err
	}

	req.Msg.TenantContext = tc

	resp, err := s.pipeline.RetryJob(ctx, req)
	if err != nil {
		err = s.publicError(ctx, "RetryJob", err)
		s.recordMetrics(ctx, "RetryJob", start, connect.CodeOf(err))
		return nil, err
	}

	s.recordMetrics(ctx, "RetryJob", start, connect.Code(0))
	return resp, nil
}

// JobNotFoundError is the NotFound error for a job the caller cannot see. It
// is the same for a missing job, another tenant's job and, for a caller that
// is not an admin, another user's job, so it reveals none of them.
func JobNotFoundError(jobID string) error {
	return fmt.Errorf("job %q not found for this tenant. Check the job ID that \"crosscodex run start\" printed when the job was submitted", jobID)
}

// authorizeJobOwner refuses a caller other than an admin who did not create
// jobID, looking the job up in the caller's tenant. The refusal is the
// NotFound of a missing job (JobNotFoundError). method names the RPC for
// errors and metrics.
func (s *Service) authorizeJobOwner(ctx context.Context, method string, start time.Time, identity *authn.Identity, tc *pb.TenantContext, jobID string) error {
	if authn.IsAdmin(*identity) {
		return nil
	}
	getResp, err := s.pipeline.GetJob(ctx, connect.NewRequest(&pb.GetJobRequest{
		TenantContext: tc,
		JobId:         jobID,
	}))
	if err != nil {
		err = s.publicError(ctx, method, err)
		s.recordMetrics(ctx, method, start, connect.CodeOf(err))
		return err
	}
	if getResp.Msg.GetJob() == nil {
		return connect.NewError(connect.CodeInternal, errors.New("backend returned nil job"))
	}
	if getResp.Msg.GetJob().GetAudit().GetCreatedBy() != identity.Subject {
		s.recordMetrics(ctx, method, start, connect.CodeNotFound)
		return connect.NewError(connect.CodeNotFound, JobNotFoundError(jobID))
	}
	return nil
}
