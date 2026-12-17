package filesapi

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"

	"filestore/internal/apierr"
)

// SFNAPI is the part of *sfn.Client that StepFunctions uses.
type SFNAPI interface {
	StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	StopExecution(ctx context.Context, in *sfn.StopExecutionInput, opts ...func(*sfn.Options)) (*sfn.StopExecutionOutput, error)
}

// StepFunctions is the Workflows implementation on top of AWS Step Functions.
type StepFunctions struct {
	Client     SFNAPI
	RestoreARN string // empty until the restore workflow is deployed
}

// RestoreAvailable reports whether a restore state machine is configured.
func (w *StepFunctions) RestoreAvailable() bool { return w.RestoreARN != "" }

// StartRestore starts the restore workflow with the input {"fileId": "..."}.
func (w *StepFunctions) StartRestore(ctx context.Context, fileID string) (string, error) {
	if w.RestoreARN == "" {
		return "", apierr.Unavailable("the restore workflow is not deployed yet")
	}
	input, err := json.Marshal(map[string]string{"fileId": fileID})
	if err != nil {
		return "", err
	}
	out, err := w.Client.StartExecution(ctx, &sfn.StartExecutionInput{
		StateMachineArn: &w.RestoreARN,
		Input:           aws.String(string(input)),
	})
	if err != nil {
		return "", fmt.Errorf("start execution: %w", err)
	}
	return aws.ToString(out.ExecutionArn), nil
}

// Stop stops an execution. One that no longer exists counts as stopped.
func (w *StepFunctions) Stop(ctx context.Context, executionArn string) error {
	_, err := w.Client.StopExecution(ctx, &sfn.StopExecutionInput{
		ExecutionArn: &executionArn,
		Cause:        aws.String("file deleted"),
	})
	if err != nil && !apierr.HasCode(err, "ExecutionDoesNotExist") {
		return fmt.Errorf("stop execution: %w", err)
	}
	return nil
}
