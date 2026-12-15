package files

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fakeDB is a stand-in for DynamoDB. Each field is optional.
type fakeDB struct {
	put func(*dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error)
	get func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error)
	upd func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error)
}

func (f fakeDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return f.put(in)
}
func (f fakeDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return f.get(in)
}
func (f fakeDB) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return f.upd(in)
}

var ccf = &types.ConditionalCheckFailedException{}

func fixedNow() time.Time { return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) }

func TestBuildTransitionCondition(t *testing.T) {
	in, err := buildTransition("files", "f1", Compressing, "NOW", nil)
	if err != nil {
		t.Fatal(err)
	}
	cond := *in.ConditionExpression
	if !strings.Contains(cond, "attribute_exists(fileId)") || !strings.Contains(cond, "#status IN (:src0, :src1)") {
		t.Errorf("unexpected condition: %s", cond)
	}
	if got := in.ExpressionAttributeValues[":src0"].(*types.AttributeValueMemberS).Value; got != "UPLOADED" {
		t.Errorf(":src0 = %s, want UPLOADED", got)
	}
	if got := in.ExpressionAttributeValues[":src1"].(*types.AttributeValueMemberS).Value; got != "FAILED" {
		t.Errorf(":src1 = %s, want FAILED", got)
	}
	if _, bad := in.ExpressionAttributeValues[":src2"]; bad {
		t.Error("Claim must have exactly two source states")
	}
}

func TestBuildTransitionSetAndRemove(t *testing.T) {
	in, err := buildTransition("files", "f1", Compressing, "NOW", []UpdateOption{
		Set("executionArn", "arn:x"), Remove("failureReason"),
	})
	if err != nil {
		t.Fatal(err)
	}
	expr := *in.UpdateExpression
	if !strings.HasPrefix(expr, "SET #status = :to, #updatedAt = :now, #s0 = :s0") || !strings.Contains(expr, "REMOVE #r0") {
		t.Errorf("unexpected update expression: %s", expr)
	}
	if in.ExpressionAttributeNames["#s0"] != "executionArn" || in.ExpressionAttributeNames["#r0"] != "failureReason" {
		t.Errorf("unexpected names: %v", in.ExpressionAttributeNames)
	}
}

func TestBuildTransitionRejectsUploading(t *testing.T) {
	if _, err := buildTransition("files", "f1", Uploading, "NOW", nil); err == nil {
		t.Error("UPLOADING must not be reachable by a transition")
	}
}

func TestCreateForcesUploadingAndTimestamps(t *testing.T) {
	var put *dynamodb.PutItemInput
	s := &Store{Table: "files", Now: fixedNow, DB: fakeDB{put: func(in *dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) {
		put = in
		return &dynamodb.PutItemOutput{}, nil
	}}}
	if err := s.Create(context.Background(), Record{FileID: "f1", FileName: "a.txt", Size: 5, Status: Compressed}); err != nil {
		t.Fatal(err)
	}
	var r Record
	if err := attributevalue.UnmarshalMap(put.Item, &r); err != nil {
		t.Fatal(err)
	}
	if r.Status != Uploading || r.CreatedAt != "2026-12-12T10:00:00Z" || r.UpdatedAt != r.CreatedAt {
		t.Errorf("unexpected record: %+v", r)
	}
	if *put.ConditionExpression != "attribute_not_exists(fileId)" {
		t.Errorf("Create must not overwrite: %s", *put.ConditionExpression)
	}
}

func TestCreateConflict(t *testing.T) {
	s := &Store{Table: "files", DB: fakeDB{put: func(*dynamodb.PutItemInput) (*dynamodb.PutItemOutput, error) { return nil, ccf }}}
	if err := s.Create(context.Background(), Record{FileID: "f1"}); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("got %v, want ErrAlreadyExists", err)
	}
}

func TestTransitionSuccess(t *testing.T) {
	s := &Store{Table: "files", Now: fixedNow, DB: fakeDB{upd: func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) {
		attrs, _ := attributevalue.MarshalMap(Record{FileID: "f1", Status: Uploaded})
		return &dynamodb.UpdateItemOutput{Attributes: attrs}, nil
	}}}
	r, err := s.Transition(context.Background(), "f1", Uploaded)
	if err != nil || r.Status != Uploaded {
		t.Errorf("got %+v, %v", r, err)
	}
}

func TestTransitionWrongStatus(t *testing.T) {
	s := &Store{Table: "files", DB: fakeDB{
		upd: func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) { return nil, ccf },
		get: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			item, _ := attributevalue.MarshalMap(Record{FileID: "f1", Status: Restoring})
			return &dynamodb.GetItemOutput{Item: item}, nil
		},
	}}
	_, err := s.Transition(context.Background(), "f1", Compressing)
	var te *TransitionError
	if !errors.As(err, &te) || te.Current != Restoring || te.To != Compressing {
		t.Errorf("got %v, want TransitionError{Current: RESTORING, To: COMPRESSING}", err)
	}
}

func TestTransitionNotFound(t *testing.T) {
	s := &Store{Table: "files", DB: fakeDB{
		upd: func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) { return nil, ccf },
		get: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) { return &dynamodb.GetItemOutput{}, nil },
	}}
	if _, err := s.Transition(context.Background(), "nope", Uploaded); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestTransitionOtherErrorsPassThrough(t *testing.T) {
	boom := errors.New("network down")
	s := &Store{Table: "files", DB: fakeDB{upd: func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) { return nil, boom }}}
	if _, err := s.Transition(context.Background(), "f1", Uploaded); !errors.Is(err, boom) {
		t.Errorf("got %v, want the original error", err)
	}
}