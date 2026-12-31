// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

type fakeDescribeImagesClient struct {
	fn     func(ctx context.Context, params *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error)
	inputs []*ecr.DescribeImagesInput
}

func (f *fakeDescribeImagesClient) DescribeImages(
	ctx context.Context,
	params *ecr.DescribeImagesInput,
	_ ...func(*ecr.Options),
) (*ecr.DescribeImagesOutput, error) {
	f.inputs = append(f.inputs, params)
	return f.fn(ctx, params)
}

func TestListRecentTagsPrioritizesMostRecentlyPushedAcrossPages(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	client := &fakeDescribeImagesClient{
		fn: func(_ context.Context, params *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
			if awsv2.ToString(params.NextToken) == "" {
				return &ecr.DescribeImagesOutput{
					ImageDetails: []types.ImageDetail{
						{ImageTags: []string{"0.0.1", " 0.0.2 ", ""}, ImagePushedAt: awsv2.Time(t1)},
						{ImageTags: []string{"z-recent-2"}, ImagePushedAt: awsv2.Time(t3)},
						{ImageTags: []string{"unpushed-nil-time"}},
					},
					NextToken: awsv2.String("page-2"),
				}, nil
			}
			return &ecr.DescribeImagesOutput{
				ImageDetails: []types.ImageDetail{
					{ImageTags: []string{"m-mid"}, ImagePushedAt: awsv2.Time(t2)},
					{ImageTags: []string{"z-newest", "z-recent-2"}, ImagePushedAt: awsv2.Time(t4)},
				},
			}, nil
		},
	}

	resp, err := ListRecentTags(context.Background(), client, "123456789012", "/team/api/", 2)
	if err != nil {
		t.Fatalf("ListRecentTags() error = %v", err)
	}
	if resp.Complete {
		t.Fatal("Complete = true, want false when unique tags exceed limit")
	}
	// z-newest and z-recent-2 both received t4 (tie-broken ascending by tag name),
	// beating older alphabetically earlier tags like 0.0.1 / 0.0.2 / m-mid.
	want := []string{"z-newest", "z-recent-2"}
	if !slices.Equal(resp.Tags, want) {
		t.Fatalf("Tags = %v, want %v", resp.Tags, want)
	}
	if len(client.inputs) != 2 {
		t.Fatalf("DescribeImages calls = %d, want 2", len(client.inputs))
	}
	if got := awsv2.ToString(client.inputs[0].RegistryId); got != "123456789012" {
		t.Fatalf("RegistryId = %q, want 123456789012", got)
	}
	if got := awsv2.ToString(client.inputs[0].RepositoryName); got != "team/api" {
		t.Fatalf("RepositoryName = %q, want team/api", got)
	}
	if client.inputs[0].Filter == nil || client.inputs[0].Filter.TagStatus != types.TagStatusTagged {
		t.Fatalf("Filter = %+v, want TagStatus=TAGGED", client.inputs[0].Filter)
	}
}

func TestListRecentTagsCompleteEmptyAndPaginationGuards(t *testing.T) {
	t.Parallel()

	t.Run("complete_within_limit", func(t *testing.T) {
		t.Parallel()
		t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		client := &fakeDescribeImagesClient{
			fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
				return &ecr.DescribeImagesOutput{
					ImageDetails: []types.ImageDetail{
						{ImageTags: []string{"older"}, ImagePushedAt: awsv2.Time(t1)},
						{ImageTags: []string{"newer"}, ImagePushedAt: awsv2.Time(t2)},
					},
				}, nil
			},
		}
		resp, err := ListRecentTags(context.Background(), client, "", "team/api", 5)
		if err != nil {
			t.Fatalf("ListRecentTags() error = %v", err)
		}
		if !resp.Complete {
			t.Fatal("Complete = false, want true")
		}
		if want := []string{"newer", "older"}; !slices.Equal(resp.Tags, want) {
			t.Fatalf("Tags = %v, want %v", resp.Tags, want)
		}
		if client.inputs[0].RegistryId != nil {
			t.Fatalf("RegistryId = %v, want nil when blank", client.inputs[0].RegistryId)
		}
	})

	t.Run("nil_output_is_empty_complete", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeImagesClient{
			fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
				return nil, nil
			},
		}
		resp, err := ListRecentTags(context.Background(), client, "", "team/api", 5)
		if err != nil {
			t.Fatalf("ListRecentTags() error = %v", err)
		}
		if !resp.Complete || len(resp.Tags) != 0 {
			t.Fatalf("resp = %+v, want empty complete", resp)
		}
	})

	t.Run("duplicate_next_token_marks_incomplete", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeImagesClient{
			fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
				return &ecr.DescribeImagesOutput{
					ImageDetails: []types.ImageDetail{{ImageTags: []string{"v1"}}},
					NextToken:    awsv2.String("loop-token"),
				}, nil
			},
		}
		resp, err := ListRecentTags(context.Background(), client, "", "team/api", 5)
		if err != nil {
			t.Fatalf("ListRecentTags() error = %v", err)
		}
		if resp.Complete {
			t.Fatal("Complete = true, want false on duplicate next token")
		}
		if len(client.inputs) != 2 {
			t.Fatalf("calls = %d, want 2", len(client.inputs))
		}
	})

	t.Run("empty_page_with_next_token_marks_incomplete", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeImagesClient{
			fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
				return &ecr.DescribeImagesOutput{NextToken: awsv2.String("next-empty")}, nil
			},
		}
		resp, err := ListRecentTags(context.Background(), client, "", "team/api", 5)
		if err != nil {
			t.Fatalf("ListRecentTags() error = %v", err)
		}
		if resp.Complete {
			t.Fatal("Complete = true, want false on non-progressing empty page")
		}
		if len(client.inputs) != 1 {
			t.Fatalf("calls = %d, want 1", len(client.inputs))
		}
	})

	t.Run("page_cap_marks_incomplete", func(t *testing.T) {
		t.Parallel()
		page := 0
		client := &fakeDescribeImagesClient{
			fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
				page++
				return &ecr.DescribeImagesOutput{
					ImageDetails: []types.ImageDetail{{ImageTags: []string{fmt.Sprintf("v-%02d", page)}}},
					NextToken:    awsv2.String(fmt.Sprintf("tok-%d", page)),
				}, nil
			},
		}
		resp, err := ListRecentTags(context.Background(), client, "", "team/api", 100)
		if err != nil {
			t.Fatalf("ListRecentTags() error = %v", err)
		}
		if resp.Complete {
			t.Fatal("Complete = true, want false when page cap reached")
		}
		if len(client.inputs) != maxDescribeImagesPages {
			t.Fatalf("calls = %d, want %d", len(client.inputs), maxDescribeImagesPages)
		}
	})
}

func TestListRecentTagsValidationAndErrorClassification(t *testing.T) {
	t.Parallel()

	if _, err := ListRecentTags(context.Background(), nil, "", "team/api", 5); err == nil {
		t.Fatal("nil client error = nil, want error")
	}
	stub := &fakeDescribeImagesClient{}
	if _, err := ListRecentTags(context.Background(), stub, "", " / ", 5); err == nil {
		t.Fatal("blank repo error = nil, want error")
	}
	if _, err := ListRecentTags(context.Background(), stub, "", "team/api", 0); err == nil {
		t.Fatal("limit=0 error = nil, want error")
	}
	if _, err := ListRecentTags(context.Background(), stub, "", "team/api", maxRecentTagLimit+1); err == nil {
		t.Fatal("limit>max error = nil, want error")
	}

	apiErr := &smithy.GenericAPIError{
		Code:    "AccessDeniedException",
		Message: "arn:aws:iam::123456789012:role/secret-role denied",
		Fault:   smithy.FaultClient,
	}
	deniedClient := &fakeDescribeImagesClient{
		fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
			return nil, apiErr
		},
	}
	_, err := ListRecentTags(context.Background(), deniedClient, "123456789012", "team/api", 5)
	if err == nil {
		t.Fatal("AccessDeniedException error = nil, want error")
	}
	if strings.Contains(err.Error(), "secret-role") {
		t.Fatalf("error leaked raw AWS role message: %v", err)
	}
	var failure regfail.RegistryFailure
	if !errors.As(err, &failure) || failure.Class != regfail.RegistryFailureAuthDenied {
		t.Fatalf("failure = %+v, want class %q", failure, regfail.RegistryFailureAuthDenied)
	}
}

func TestManifestDigestClientListTagsUsesDescribeImagesWhenWired(t *testing.T) {
	t.Parallel()

	var nilClient *ManifestDigestClient
	if got := nilClient.WithDescribeImages(&fakeDescribeImagesClient{}, "123456789012"); got != nil {
		t.Fatalf("nil.WithDescribeImages() = %v, want nil", got)
	}

	distCalled := false
	base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
		distCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"team/api","tags":["alpha","beta"]}`))
	})
	client, err := NewManifestDigestClient(base)
	if err != nil {
		t.Fatalf("NewManifestDigestClient() error = %v", err)
	}

	// Without DescribeImages wired, delegates to Distribution /v2/<repo>/tags/list.
	resp, err := client.ListTags(context.Background(), "team/api", 5)
	if err != nil {
		t.Fatalf("ListTags(fallback) error = %v", err)
	}
	if !distCalled || !slices.Equal(resp.Tags, []string{"alpha", "beta"}) {
		t.Fatalf("fallback ListTags = %+v (distCalled=%v), want [alpha beta]", resp, distCalled)
	}

	// With DescribeImages wired, uses DescribeImages recency ordering without hitting /tags/list.
	distCalled = false
	newer := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	older := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	client.WithDescribeImages(&fakeDescribeImagesClient{
		fn: func(context.Context, *ecr.DescribeImagesInput) (*ecr.DescribeImagesOutput, error) {
			return &ecr.DescribeImagesOutput{
				ImageDetails: []types.ImageDetail{
					{ImageTags: []string{"0.0.1"}, ImagePushedAt: awsv2.Time(older)},
					{ImageTags: []string{"v2.9.0"}, ImagePushedAt: awsv2.Time(newer)},
				},
			}, nil
		},
	}, "123456789012")
	resp, err = client.ListTags(context.Background(), "team/api", 1)
	if err != nil {
		t.Fatalf("ListTags(describeImages) error = %v", err)
	}
	if distCalled {
		t.Fatal("ListTags(describeImages) unexpectedly called Distribution /tags/list")
	}
	if resp.Complete || !slices.Equal(resp.Tags, []string{"v2.9.0"}) {
		t.Fatalf("describeImages ListTags = %+v, want [v2.9.0] Complete=false", resp)
	}
}
