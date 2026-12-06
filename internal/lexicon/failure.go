package lexicon

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/eval"
)

// Error classes of a failed generation (ErrorClass): pipeline_events.reason
// of a lexicon failure event.
const (
	ClassInvalidReply   = "invalid_reply"
	ClassEmpty          = "empty"
	ClassTruncated      = "truncated"
	ClassRefused        = "refused"
	ClassEmptyReply     = "empty_reply"
	// ClassMalformed: the endpoint answered 200 with a body that is not a
	// chat completion (not JSON, no choices).
	ClassMalformed = "malformed_response"
	// ClassBodyRead: the endpoint answered but its body could not be read.
	ClassBodyRead = "body_read"
	ClassHTTP           = "http_" // + the status code, e.g. http_503
	ClassTimeout        = "timeout"
	ClassCancelled      = "cancelled"
	ClassUnreachable    = "unreachable"
	ClassInvalidRequest = "invalid_request"
	ClassError          = "error"
)

// ErrorClass names a generation error with a short token that never carries
// a provider body (it can echo the prompt).
func ErrorClass(err error) string {
	var se *eval.StatusError
	var me *eval.MalformedResponseError
	var be *eval.BodyReadError
	var ue *url.Error
	switch {
	case errors.Is(err, ErrInvalidRequest):
		return ClassInvalidRequest
	case errors.Is(err, ErrInvalidReply):
		return ClassInvalidReply
	case errors.Is(err, ErrEmptyLexicon):
		return ClassEmpty
	case errors.Is(err, eval.ErrTruncatedResponse):
		return ClassTruncated
	case errors.Is(err, eval.ErrRefusalResponse):
		return ClassRefused
	case errors.Is(err, eval.ErrThinkingOnlyResponse), errors.Is(err, eval.ErrEmptyResponse):
		return ClassEmptyReply
	case errors.As(err, &se):
		return fmt.Sprintf("%s%d", ClassHTTP, se.Code)
	case errors.As(err, &me):
		return ClassMalformed
	case errors.As(err, &be):
		return ClassBodyRead
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout
	case errors.Is(err, context.Canceled):
		return ClassCancelled
	case errors.As(err, &ue):
		return ClassUnreachable
	}
	return ClassError
}

// failureEventTimeout bounds the failure event's insert. It runs on a context
// detached from the request's cancellation: the request may be what timed out.
const failureEventTimeout = 5 * time.Second

// FailureEvent is the pipeline_events row recording a failed generation
// (CONTRACT §1.7, §2.21 "Failures"): stage lexicon, event error, the error
// class as reason, the book in detail.book_dir (and detail.asin).
func FailureEvent(req Request, model, actor string, took time.Duration, err error) db.PipelineEvent {
	detail := map[string]any{"book_dir": req.BookDir, "error_class": ErrorClass(err)}
	if req.ASIN != "" {
		detail["asin"] = req.ASIN
	}
	return db.PipelineEvent{
		Stage: db.StageLexicon, Event: db.EventError, RunnerHost: actor, Model: model,
		DurationMS: db.Int64Ptr(took.Milliseconds()), Reason: ErrorClass(err), Detail: detail,
	}
}

// recordFailure appends a failed generation's event, best-effort: the
// returned error is the generation's, with an append failure noted in its
// message (never in its chain, so errors.Is still classifies the failure).
// A cancelled generation is not recorded: the caller gave up, the provider
// did not fail.
func recordFailure(ctx context.Context, ev db.EventAppender, req Request, model, actor string, took time.Duration, err error) error {
	if ev == nil || errors.Is(err, context.Canceled) {
		return err
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failureEventTimeout)
	defer cancel()
	if aerr := ev.AppendEvent(actx, FailureEvent(req, model, actor, took, err)); aerr != nil {
		return fmt.Errorf("%w (recording the failure also failed: %v)", err, aerr)
	}
	return err
}
