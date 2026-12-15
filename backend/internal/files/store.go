package files

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var (
	// ErrNotFound means there is no record with this fileId.
	ErrNotFound = errors.New("file not found")
	// ErrAlreadyExists means Create found a record with this fileId.
	ErrAlreadyExists = errors.New("file already exists")
)

// TransitionError is returned when the record exists but is not in a status
// that allows the requested transition. Current is the status found.
type TransitionError struct {
	FileID  string
	Current Status
	To      Status
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("file %s: cannot move %s -> %s", e.FileID, e.Current, e.To)
}

// DynamoAPI is the part of *dynamodb.Client that Store uses. Tests replace it.
type DynamoAPI interface {
	PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// Store reads and writes file records.
type Store struct {
	DB    DynamoAPI
	Table string
	Now   func() time.Time // defaults to time.Now
}

func (s *Store) now() string {
	n := time.Now
	if s.Now != nil {
		n = s.Now
	}
	return n().UTC().Format(time.RFC3339)
}

// Create stores a new record in status UPLOADING. It fails with
// ErrAlreadyExists if the fileId is taken.
func (s *Store) Create(ctx context.Context, r Record) error {
	r.Status = Uploading
	r.CreatedAt = s.now()
	r.UpdatedAt = r.CreatedAt
	item, err := attributevalue.MarshalMap(r)
	if err != nil {
		return err
	}
	_, err = s.DB.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           &s.Table,
		Item:                item,
		ConditionExpression: strPtr("attribute_not_exists(fileId)"),
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrAlreadyExists
	}
	return err
}

// Get returns the record or ErrNotFound.
func (s *Store) Get(ctx context.Context, fileID string) (Record, error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &s.Table,
		Key:            key(fileID),
		ConsistentRead: boolPtr(true),
	})
	if err != nil {
		return Record{}, err
	}
	if out.Item == nil {
		return Record{}, ErrNotFound
	}
	var r Record
	if err := attributevalue.UnmarshalMap(out.Item, &r); err != nil {
		return Record{}, err
	}
	return r, nil
}

// UpdateOption adds extra attribute changes to a Transition. They are applied
// in the same atomic update as the status change.
type UpdateOption func(*update)

type update struct {
	sets    map[string]any
	removes []string
}

// Set assigns an attribute together with the status change.
func Set(attr string, value any) UpdateOption {
	return func(u *update) { u.sets[attr] = value }
}

// Remove deletes an attribute together with the status change.
func Remove(attr string) UpdateOption {
	return func(u *update) { u.removes = append(u.removes, attr) }
}

// Transition moves a file to status `to` with one conditional update. It only
// succeeds if the current status is one of Sources(to). It returns:
//   - the updated record on success,
//   - ErrNotFound if there is no such file,
//   - *TransitionError if the file is in a status that does not allow it.
func (s *Store) Transition(ctx context.Context, fileID string, to Status, opts ...UpdateOption) (Record, error) {
	in, err := buildTransition(s.Table, fileID, to, s.now(), opts)
	if err != nil {
		return Record{}, err
	}
	out, err := s.DB.UpdateItem(ctx, in)
	if err != nil {
		var ccf *types.ConditionalCheckFailedException
		if !errors.As(err, &ccf) {
			return Record{}, err
		}
		cur, gerr := s.Get(ctx, fileID)
		if gerr != nil {
			return Record{}, gerr // ErrNotFound or a read error
		}
		return Record{}, &TransitionError{FileID: fileID, Current: cur.Status, To: to}
	}
	var r Record
	if err := attributevalue.UnmarshalMap(out.Attributes, &r); err != nil {
		return Record{}, err
	}
	return r, nil
}

// buildTransition builds the UpdateItem request. It is separate from
// Transition so tests can inspect the expression without a database.
func buildTransition(table, fileID string, to Status, now string, opts []UpdateOption) (*dynamodb.UpdateItemInput, error) {
	sources := Sources(to)
	if len(sources) == 0 {
		return nil, fmt.Errorf("status %s cannot be entered by a transition", to)
	}

	u := &update{sets: map[string]any{}}
	for _, o := range opts {
		o(u)
	}

	names := map[string]string{"#status": "status", "#updatedAt": "updatedAt"}
	values := map[string]types.AttributeValue{
		":to":  &types.AttributeValueMemberS{Value: string(to)},
		":now": &types.AttributeValueMemberS{Value: now},
	}

	sets := []string{"#status = :to", "#updatedAt = :now"}
	for i, attr := range sortedKeys(u.sets) {
		n, v := fmt.Sprintf("#s%d", i), fmt.Sprintf(":s%d", i)
		av, err := attributevalue.Marshal(u.sets[attr])
		if err != nil {
			return nil, err
		}
		names[n], values[v] = attr, av
		sets = append(sets, n+" = "+v)
	}
	expr := "SET " + strings.Join(sets, ", ")

	if len(u.removes) > 0 {
		var rm []string
		for i, attr := range u.removes {
			n := fmt.Sprintf("#r%d", i)
			names[n] = attr
			rm = append(rm, n)
		}
		expr += " REMOVE " + strings.Join(rm, ", ")
	}

	var in []string
	for i, src := range sources {
		p := fmt.Sprintf(":src%d", i)
		values[p] = &types.AttributeValueMemberS{Value: string(src)}
		in = append(in, p)
	}
	cond := "attribute_exists(fileId) AND #status IN (" + strings.Join(in, ", ") + ")"

	return &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       key(fileID),
		UpdateExpression:          &expr,
		ConditionExpression:       &cond,
		ExpressionAttributeNames:  names,
		ExpressionAttributeValues: values,
		ReturnValues:              types.ReturnValueAllNew,
	}, nil
}

func key(fileID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"fileId": &types.AttributeValueMemberS{Value: fileID}}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// small insertion sort keeps the expression deterministic without extra imports
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }