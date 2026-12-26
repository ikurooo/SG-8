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
	del func(*dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error)
	scn func(*dynamodb.ScanInput) (*dynamodb.ScanOutput, error)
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

func (f fakeDB) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return f.del(in)
}
func (f fakeDB) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	return f.scn(in)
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

func TestListFollowsPagesAndSortsNewestFirst(t *testing.T) {
	item := func(id, created string) map[string]types.AttributeValue {
		m, _ := attributevalue.MarshalMap(Record{FileID: id, CreatedAt: created, Status: Uploaded})
		return m
	}
	calls := 0
	s := &Store{Table: "files", DB: fakeDB{scn: func(in *dynamodb.ScanInput) (*dynamodb.ScanOutput, error) {
		calls++
		if calls == 1 {
			return &dynamodb.ScanOutput{
				Items:            []map[string]types.AttributeValue{item("a", "2026-01-01T00:00:00Z"), item("b", "2026-03-01T00:00:00Z")},
				LastEvaluatedKey: key("b"),
			}, nil
		}
		if in.ExclusiveStartKey == nil {
			t.Error("second page must continue from LastEvaluatedKey")
		}
		return &dynamodb.ScanOutput{Items: []map[string]types.AttributeValue{item("c", "2026-02-01T00:00:00Z")}}, nil
	}}}
	got, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.FileID)
	}
	if calls != 2 || strings.Join(ids, ",") != "b,c,a" {
		t.Errorf("calls=%d order=%v, want 2 calls and b,c,a", calls, ids)
	}
}

func TestListEmptyIsNotNil(t *testing.T) {
	s := &Store{Table: "files", DB: fakeDB{scn: func(*dynamodb.ScanInput) (*dynamodb.ScanOutput, error) { return &dynamodb.ScanOutput{}, nil }}}
	got, err := s.List(context.Background())
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("got %#v, %v; want an empty, non-nil slice", got, err)
	}
}

func TestDeleteUsesTheKey(t *testing.T) {
	var got *dynamodb.DeleteItemInput
	s := &Store{Table: "files", DB: fakeDB{del: func(in *dynamodb.DeleteItemInput) (*dynamodb.DeleteItemOutput, error) {
		got = in
		return &dynamodb.DeleteItemOutput{}, nil
	}}}
	if err := s.Delete(context.Background(), "f1"); err != nil {
		t.Fatal(err)
	}
	if *got.TableName != "files" || got.Key["fileId"].(*types.AttributeValueMemberS).Value != "f1" {
		t.Errorf("unexpected input: %+v", got)
	}
}

func TestBuildSetWhileKeepsStatusAndRequiresIt(t *testing.T) {
	in, err := buildSetWhile("files", "f1", Restoring, "NOW", []UpdateOption{Set("executionArn", "arn:x")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(*in.UpdateExpression, "#status =") {
		t.Errorf("status must not be changed: %s", *in.UpdateExpression)
	}
	if !strings.Contains(*in.UpdateExpression, "#s0 = :s0") || *in.ConditionExpression != "attribute_exists(fileId) AND #status = :cur" {
		t.Errorf("unexpected expressions: %s | %s", *in.UpdateExpression, *in.ConditionExpression)
	}
	if _, err := buildSetWhile("files", "f1", "BOGUS", "NOW", nil); err == nil {
		t.Error("an unknown status must be rejected")
	}
}

func TestSetWhileWrongStatus(t *testing.T) {
	s := &Store{Table: "files", DB: fakeDB{
		upd: func(*dynamodb.UpdateItemInput) (*dynamodb.UpdateItemOutput, error) { return nil, ccf },
		get: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			item, _ := attributevalue.MarshalMap(Record{FileID: "f1", Status: Restored})
			return &dynamodb.GetItemOutput{Item: item}, nil
		},
	}}
	_, err := s.SetWhile(context.Background(), "f1", Restoring, Set("executionArn", "x"))
	var te *TransitionError
	if !errors.As(err, &te) || te.Current != Restored {
		t.Errorf("got %v, want a TransitionError with Current RESTORED", err)
	}
}
