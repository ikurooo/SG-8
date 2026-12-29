package files

import (
	"context"
	"errors"
	"fmt"
	"sort"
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
// that allows the requested change. Current is the status found.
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
	DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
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

// List returns all records, newest first. It reads the whole table, which is
// fine for a single-user store; add an index before this grows large.
func (s *Store) List(ctx context.Context) ([]Record, error) {
	out := []Record{}
	var start map[string]types.AttributeValue
	for {
		res, err := s.DB.Scan(ctx, &dynamodb.ScanInput{
			TableName:         &s.Table,
			ExclusiveStartKey: start,
			ConsistentRead:    boolPtr(true),
		})
		if err != nil {
			return nil, err
		}
		for _, item := range res.Items {
			var r Record
			if err := attributevalue.UnmarshalMap(item, &r); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		if len(res.LastEvaluatedKey) == 0 {
			break
		}
		start = res.LastEvaluatedKey
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].FileID < out[j].FileID
	})
	return out, nil
}

// Delete removes the record. Deleting a record that does not exist is not an error.
func (s *Store) Delete(ctx context.Context, fileID string) error {
	_, err := s.DB.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.Table, Key: key(fileID)})
	return err
}

// UpdateOption adds extra attribute changes to an update. They are applied in
// the same atomic update as the rest of the change.
type UpdateOption func(*update)

type update struct {
	sets    map[string]any
	removes []string
}

// Set assigns an attribute.
func Set(attr string, value any) UpdateOption {
	return func(u *update) { u.sets[attr] = value }
}

// Remove deletes an attribute.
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
	return s.run(ctx, in, fileID, to)
}

// SetWhile changes attributes without changing the status, but only while the
// file is still in `status`. Errors are the same as for Transition.
func (s *Store) SetWhile(ctx context.Context, fileID string, status Status, opts ...UpdateOption) (Record, error) {
	in, err := buildSetWhile(s.Table, fileID, status, s.now(), opts)
	if err != nil {
		return Record{}, err
	}
	return s.run(ctx, in, fileID, status)
}

func (s *Store) run(ctx context.Context, in *dynamodb.UpdateItemInput, fileID string, to Status) (Record, error) {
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

	names := map[string]string{"#status": "status", "#updatedAt": "updatedAt"}
	values := map[string]types.AttributeValue{
		":to":  &types.AttributeValueMemberS{Value: string(to)},
		":now": &types.AttributeValueMemberS{Value: now},
	}
	sets, removes, err := applyOptions(opts, names, values)
	if err != nil {
		return nil, err
	}

	var in []string
	for i, src := range sources {
		p := fmt.Sprintf(":src%d", i)
		values[p] = &types.AttributeValueMemberS{Value: string(src)}
		in = append(in, p)
	}
	cond := "attribute_exists(fileId) AND #status IN (" + strings.Join(in, ", ") + ")"

	return updateInput(table, fileID, append([]string{"#status = :to", "#updatedAt = :now"}, sets...), removes, cond, names, values), nil
}

// buildSetWhile builds an update that keeps the status and requires it to match.
func buildSetWhile(table, fileID string, status Status, now string, opts []UpdateOption) (*dynamodb.UpdateItemInput, error) {
	if !Valid(status) {
		return nil, fmt.Errorf("unknown status %q", status)
	}
	names := map[string]string{"#status": "status", "#updatedAt": "updatedAt"}
	values := map[string]types.AttributeValue{
		":cur": &types.AttributeValueMemberS{Value: string(status)},
		":now": &types.AttributeValueMemberS{Value: now},
	}
	sets, removes, err := applyOptions(opts, names, values)
	if err != nil {
		return nil, err
	}
	cond := "attribute_exists(fileId) AND #status = :cur"
	return updateInput(table, fileID, append([]string{"#updatedAt = :now"}, sets...), removes, cond, names, values), nil
}

func updateInput(table, fileID string, sets, removes []string, cond string, names map[string]string, values map[string]types.AttributeValue) *dynamodb.UpdateItemInput {
	expr := "SET " + strings.Join(sets, ", ")
	if len(removes) > 0 {
		expr += " REMOVE " + strings.Join(removes, ", ")
	}
	return &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       key(fileID),
		UpdateExpression:          &expr,
		ConditionExpression:       &cond,
		ExpressionAttributeNames:  names,
		ExpressionAttributeValues: values,
		ReturnValues:              types.ReturnValueAllNew,
	}
}

// applyOptions turns the extra attribute changes into SET and REMOVE parts and
// registers their placeholders.
func applyOptions(opts []UpdateOption, names map[string]string, values map[string]types.AttributeValue) (sets, removes []string, err error) {
	u := &update{sets: map[string]any{}}
	for _, o := range opts {
		o(u)
	}
	for i, attr := range sortedKeys(u.sets) {
		n, v := fmt.Sprintf("#s%d", i), fmt.Sprintf(":s%d", i)
		av, merr := attributevalue.Marshal(u.sets[attr])
		if merr != nil {
			return nil, nil, merr
		}
		names[n], values[v] = attr, av
		sets = append(sets, n+" = "+v)
	}
	for i, attr := range u.removes {
		n := fmt.Sprintf("#r%d", i)
		names[n] = attr
		removes = append(removes, n)
	}
	return sets, removes, nil
}

func key(fileID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"fileId": &types.AttributeValueMemberS{Value: fileID}}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// Changes reports what a list of options sets and removes. It lets fakes in
// other packages' tests apply an update the way DynamoDB would.
func Changes(opts ...UpdateOption) (sets map[string]any, removes []string) {
	u := &update{sets: map[string]any{}}
	for _, o := range opts {
		o(u)
	}
	return u.sets, u.removes
}
