//go:build integration

package infra

// Checks the trigger and the storage policies against the deployed stack:
//   make up && make deploy
//   source env.sh
//   cd backend && go test -tags integration ./internal/infra -v
//
// Lifecycle expiry itself is not covered: only that the rules are configured.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// Keep in sync with infra/events.tf; TestRulePatternMatchesTerraform checks it.
const eventPattern = `{"detail":{"bucket":{"name":["originals"]}},"detail-type":["Object Created"],"source":["aws.s3"]}`

const ruleName = "compression-trigger"

func endpoint() string {
	if e := os.Getenv("AWS_ENDPOINT_URL"); e != "" {
		return e
	}
	return "http://localhost:4566"
}

func creds() aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
	})
}

func s3Client() *s3.Client {
	return s3.New(s3.Options{
		Region: "eu-central-1", BaseEndpoint: aws.String(endpoint()),
		Credentials: creds(), UsePathStyle: true,
	})
}

func ebClient() *eventbridge.Client {
	return eventbridge.New(eventbridge.Options{
		Region: "eu-central-1", BaseEndpoint: aws.String(endpoint()), Credentials: creds(),
	})
}

func sqsClient() *sqs.Client {
	return sqs.New(sqs.Options{
		Region: "eu-central-1", BaseEndpoint: aws.String(endpoint()), Credentials: creds(),
	})
}

func TestLifecycleRules(t *testing.T) {
	ctx := context.Background()
	c := s3Client()

	out, err := c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
		Bucket: aws.String("restored"),
	})
	if err != nil {
		t.Fatalf("restored lifecycle: %v", err)
	}
	if len(out.Rules) != 1 {
		t.Fatalf("restored: %d rules, want 1", len(out.Rules))
	}
	if r := out.Rules[0]; r.Expiration == nil || aws.ToInt32(r.Expiration.Days) != 1 {
		t.Errorf("restored: expiration %+v, want 1 day (D1)", r.Expiration)
	}

	for _, bucket := range []string{"originals", "compressed"} {
		out, err := c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
			Bucket: aws.String(bucket),
		})
		if err != nil {
			t.Fatalf("%s lifecycle: %v", bucket, err)
		}
		if len(out.Rules) != 1 {
			t.Fatalf("%s: %d rules, want 1", bucket, len(out.Rules))
		}
		a := out.Rules[0].AbortIncompleteMultipartUpload
		if a == nil || aws.ToInt32(a.DaysAfterInitiation) != 7 {
			t.Errorf("%s: abort rule %+v, want 7 days (D7)", bucket, a)
		}
		if out.Rules[0].Expiration != nil {
			t.Errorf("%s: has an expiration rule; only restored may expire objects", bucket)
		}
	}
}

func TestOriginalsPublishesToEventBridge(t *testing.T) {
	ctx := context.Background()
	out, err := s3Client().GetBucketNotificationConfiguration(ctx,
		&s3.GetBucketNotificationConfigurationInput{Bucket: aws.String("originals")})
	if err != nil {
		t.Fatalf("notification config: %v", err)
	}
	if out.EventBridgeConfiguration == nil {
		t.Fatal("originals does not publish to EventBridge, so nothing can start compression")
	}
}

func TestDeadLetterQueueExists(t *testing.T) {
	ctx := context.Background()
	if _, err := sqsClient().GetQueueUrl(ctx, &sqs.GetQueueUrlInput{
		QueueName: aws.String("compression-trigger-dlq"),
	}); err != nil {
		t.Fatalf("dlq: %v", err)
	}
}

// What S3 puts on the bus when a multipart upload is assembled.
func sampleEvent(bucket, key string) string {
	return fmt.Sprintf(`{
		"version":"0","id":"11111111-2222-3333-4444-555555555555",
		"detail-type":"Object Created","source":"aws.s3",
		"account":"000000000000","time":"2026-12-26T12:00:00Z","region":"eu-central-1",
		"resources":["arn:aws:s3:::%s"],
		"detail":{"version":"0","bucket":{"name":"%s"},
			"object":{"key":"%s","size":1234,"etag":"d41d8cd98f00b204e9800998ecf8427e"},
			"request-id":"X","requester":"000000000000","reason":"CompleteMultipartUpload"}
	}`, bucket, bucket, key)
}

func TestEventPatternMatchesRealEvents(t *testing.T) {
	ctx := context.Background()
	c := ebClient()

	cases := []struct {
		name   string
		event  string
		expect bool
	}{
		{"object in originals", sampleEvent("originals", "a1b2c3"), true},
		{"object in compressed", sampleEvent("compressed", "a1b2c3/chunks/0"), false},
		{"object in restored", sampleEvent("restored", "a1b2c3/a.bin"), false},
	}
	for _, tc := range cases {
		out, err := c.TestEventPattern(ctx, &eventbridge.TestEventPatternInput{
			EventPattern: aws.String(eventPattern),
			Event:        aws.String(tc.event),
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if out.Result != tc.expect {
			t.Errorf("%s: matched=%v, want %v", tc.name, out.Result, tc.expect)
		}
	}
}

// Only runs once the trigger is switched on.
func TestRulePatternMatchesTerraform(t *testing.T) {
	ctx := context.Background()
	out, err := ebClient().DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: aws.String(ruleName)})
	if err != nil {
		t.Skipf("rule %q not deployed (compression_state_machine_arn is empty): %v", ruleName, err)
	}
	var deployed, expected any
	if err := json.Unmarshal([]byte(aws.ToString(out.EventPattern)), &deployed); err != nil {
		t.Fatalf("deployed pattern: %v", err)
	}
	if err := json.Unmarshal([]byte(eventPattern), &expected); err != nil {
		t.Fatalf("test pattern: %v", err)
	}
	d, _ := json.Marshal(deployed)
	e, _ := json.Marshal(expected)
	if string(d) != string(e) {
		t.Errorf("pattern drift:\n deployed %s\n in test  %s", d, e)
	}
}

// A finished upload really does reach the bus and match the pattern. The test
// owns its rule and queue, so it needs no compression workflow.

func TestUploadReachesTheEventBus(t *testing.T) {
	ctx := context.Background()
	eb, sq, s3c := ebClient(), sqsClient(), s3Client()
	suffix := time.Now().UnixNano()
	probeRule := fmt.Sprintf("trigger-probe-%d", suffix)
	key := fmt.Sprintf("probe-%d", suffix)

	q, err := sq.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(probeRule)})
	if err != nil {
		t.Fatalf("create probe queue: %v", err)
	}
	t.Cleanup(func() { sq.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: q.QueueUrl}) })

	attrs, err := sq.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl: q.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{"QueueArn"},
	})
	if err != nil {
		t.Fatalf("probe queue arn: %v", err)
	}
	queueArn := attrs.Attributes["QueueArn"]

	// Same pattern as the real rule, pointed at the probe queue instead of the workflow.
	if _, err := eb.PutRule(ctx, &eventbridge.PutRuleInput{
		Name: aws.String(probeRule), EventPattern: aws.String(eventPattern),
	}); err != nil {
		t.Fatalf("put probe rule: %v", err)
	}
	t.Cleanup(func() {
		eb.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{
			Rule: aws.String(probeRule), Ids: []string{"probe"},
		})
		eb.DeleteRule(ctx, &eventbridge.DeleteRuleInput{Name: aws.String(probeRule)})
	})

	if _, err := eb.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule:    aws.String(probeRule),
		Targets: []ebtypes.Target{{Id: aws.String("probe"), Arn: aws.String(queueArn)}},
	}); err != nil {
		t.Fatalf("put probe target: %v", err)
	}

	if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("originals"), Key: aws.String(key),
		Body: strings.NewReader("hello"),
	}); err != nil {
		t.Fatalf("put object: %v", err)
	}
	t.Cleanup(func() {
		s3c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("originals"), Key: aws.String(key)})
	})

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		msgs, err := sq.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
			QueueUrl: q.QueueUrl, MaxNumberOfMessages: 10, WaitTimeSeconds: 2,
		})
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		for _, m := range msgs.Messages {
			var ev struct {
				Detail struct {
					Object struct{ Key string } `json:"object"`
				} `json:"detail"`
			}
			if err := json.Unmarshal([]byte(aws.ToString(m.Body)), &ev); err != nil {
				continue
			}
			if ev.Detail.Object.Key == key {
				return // the upload reached the bus and the pattern matched it
			}
		}
	}
	t.Fatalf("no Object Created event for %q arrived within 30s", key)
}
