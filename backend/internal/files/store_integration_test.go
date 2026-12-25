//go:build integration

package files

// Runs against the real `files` table in LocalStack:
//   make up && make deploy
//   source env.sh
//   cd backend && go test -tags integration ./internal/files -v

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func localStore(t *testing.T) *Store {
	t.Helper()
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	if endpoint == "" {
		endpoint = "http://localhost:4566"
	}
	client := dynamodb.New(dynamodb.Options{
		Region:       "eu-central-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})
	return &Store{DB: client, Table: "files"}
}

func TestLocalStackLifecycle(t *testing.T) {
	ctx := context.Background()
	s := localStore(t)
	id := fmt.Sprintf("test-%d", time.Now().UnixNano())

	if err := s.Create(ctx, Record{FileID: id, FileName: "a.bin", Size: 10, UploadID: "u1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Create(ctx, Record{FileID: id}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second create: got %v, want ErrAlreadyExists", err)
	}

	r, err := s.Transition(ctx, id, Uploaded, Remove("uploadId"))
	if err != nil || r.Status != Uploaded || r.UploadID != "" {
		t.Fatalf("complete upload: %+v, %v", r, err)
	}

	var te *TransitionError
	if _, err := s.Transition(ctx, id, Restoring); !errors.As(err, &te) || te.Current != Uploaded {
		t.Fatalf("illegal transition: got %v", err)
	}
	if _, err := s.Transition(ctx, "test-does-not-exist", Uploaded); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown file: got %v, want ErrNotFound", err)
	}

	// The property the design relies on: of many concurrent claims, exactly one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := s.Transition(ctx, id, Compressing, Set("executionArn", fmt.Sprintf("arn:%d", n)))
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("concurrent claims: %d winners, want exactly 1", wins)
	}

	got, err := s.Get(ctx, id)
	if err != nil || got.Status != Compressing || got.ExecutionArn == "" {
		t.Fatalf("final state: %+v, %v", got, err)
	}
}
