package cycle

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakeknot/Remontoire/internal/domain"
	"github.com/mistakeknot/Remontoire/internal/harness"
)

// namedJudge and namedReviewer report a t3 thread id for each call, as the t3
// harness does once a result is saved.
type namedJudge struct {
	inner Judge
	calls int
}

func (j *namedJudge) Judge(ctx context.Context, request harness.JudgmentRequest) (domain.Judgment, harness.Metadata, error) {
	judgment, metadata, err := j.inner.Judge(ctx, request)
	j.calls++
	metadata.ThreadID = []string{"judge-1", "judge-2"}[j.calls-1]
	return judgment, metadata, err
}

type namedReviewer struct{ inner Reviewer }

func (r namedReviewer) Review(ctx context.Context, request harness.ReviewRequest) (domain.Review, harness.Metadata, error) {
	review, metadata, err := r.inner.Review(ctx, request)
	metadata.ThreadID = "review-1"
	return review, metadata, err
}

func recordArchives(service *Service, result error) *[]string {
	archived := &[]string{}
	service.Archive = func(_ context.Context, threadID string) error {
		*archived = append(*archived, threadID)
		return result
	}
	return archived
}

func TestAcceptedJudgmentThreadIsArchivedOnce(t *testing.T) {
	service, _, _ := testService(t, domain.ModeProposal)
	service.Judge = &namedJudge{inner: service.Judge}
	archived := recordArchives(service, nil)
	cycle, err := service.Start(context.Background(), domain.ModeProposal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResumeProposal(context.Background(), cycle.ID); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*archived, []string{"judge-1"}) {
		t.Fatalf("archived = %v", *archived)
	}
}

func TestOnlyTheAcceptedRetryThreadIsArchived(t *testing.T) {
	service, _, _ := testService(t, domain.ModeShadow)
	calls := 0
	service.Judge = &namedJudge{inner: dynamicJudge{call: func(request harness.JudgmentRequest) domain.Judgment {
		judgment := selectedJudgment(t, request, service.Config.ProjectDir)
		if calls++; calls == 1 {
			judgment.Opportunities[0].Contract.Metric.Target = 60000
		}
		return judgment
	}}}
	archived := recordArchives(service, nil)
	if _, err := service.Start(context.Background(), domain.ModeShadow); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*archived, []string{"judge-2"}) {
		t.Fatalf("calls=%d archived = %v", calls, *archived)
	}
}

func TestRejectedJudgmentThreadIsKept(t *testing.T) {
	service, _, _ := testService(t, domain.ModeProposal)
	service.Judge = &namedJudge{inner: dynamicJudge{call: func(request harness.JudgmentRequest) domain.Judgment {
		judgment := selectedJudgment(t, request, service.Config.ProjectDir)
		judgment.Opportunities[0].Contract.Metric.Target = 60000
		return judgment
	}}}
	archived := recordArchives(service, nil)
	cycle, err := service.Start(context.Background(), domain.ModeProposal)
	if len(cycle.JudgmentRejections) == 0 {
		t.Fatalf("judgment was not rejected: cycle=%#v error=%v", cycle, err)
	}
	if len(*archived) != 0 {
		t.Fatalf("archived a rejected judgment: %v", *archived)
	}
}

func TestArchiveFailureIsRecordedAndDoesNotFailTheCycle(t *testing.T) {
	service, _, _ := testService(t, domain.ModeProposal)
	service.Judge = &namedJudge{inner: service.Judge}
	recordArchives(service, errors.New("t3 server is down"))
	cycle, err := service.Start(context.Background(), domain.ModeProposal)
	if err != nil || cycle.Stage != domain.StageAwaitingApproval {
		t.Fatalf("cycle stage=%s error=%v", cycle.Stage, err)
	}
	path, err := service.Store.Path(cycle.ID, "judgment-archive.stderr")
	if err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"judge-1", "t3 server is down"} {
		if !strings.Contains(string(note), want) {
			t.Fatalf("note %q lacks %q", note, want)
		}
	}
}

func TestAcceptedReviewThreadIsArchived(t *testing.T) {
	service, _, _, reviewer, _ := reviewedService(t, domain.VerdictPromote)
	cycle := executeToReview(t, service)
	service.Reviewers = map[string]Reviewer{"claude": namedReviewer{reviewer}}
	archived := recordArchives(service, nil)
	if _, err := service.Review(context.Background(), cycle.ID); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*archived, []string{"review-1"}) {
		t.Fatalf("archived = %v", *archived)
	}
}

func TestRejectedReviewThreadIsKept(t *testing.T) {
	service, _, _, reviewer, _ := reviewedService(t, domain.VerdictPromote)
	cycle := executeToReview(t, service)
	wrong := &dynamicReviewer{call: func(request harness.ReviewRequest) domain.Review {
		review := reviewer.call(request)
		review.ContractHash = "not-the-contract"
		return review
	}}
	service.Reviewers = map[string]Reviewer{"claude": namedReviewer{wrong}}
	archived := recordArchives(service, nil)
	if _, err := service.Review(context.Background(), cycle.ID); err == nil {
		t.Fatal("a review for another contract was accepted")
	}
	if wrong.calls != 1 || len(*archived) != 0 {
		t.Fatalf("calls=%d archived = %v", wrong.calls, *archived)
	}
}
