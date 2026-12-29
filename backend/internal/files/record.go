package files

// Record is one item of the DynamoDB table `files`.
// Field names follow docs/files-record.md. Optional attributes are omitted
// from the item while they are empty.
type Record struct {
	FileID    string `dynamodbav:"fileId"`
	FileName  string `dynamodbav:"fileName"`
	Size      int64  `dynamodbav:"size"`
	MimeType  string `dynamodbav:"mimeType"`
	Status    Status `dynamodbav:"status"`
	CreatedAt string `dynamodbav:"createdAt"`
	UpdatedAt string `dynamodbav:"updatedAt"`

	// Upload
	UploadID  string `dynamodbav:"uploadId,omitempty"`
	PartSize  int64  `dynamodbav:"partSize,omitempty"`
	PartCount int    `dynamodbav:"partCount,omitempty"`

	// Compression
	Engine         string `dynamodbav:"engine,omitempty"`
	Level          int    `dynamodbav:"level,omitempty"`
	ChunkSize      int64  `dynamodbav:"chunkSize,omitempty"`
	ChunkCount     int    `dynamodbav:"chunkCount,omitempty"`
	CompressedSize int64  `dynamodbav:"compressedSize,omitempty"`
	ManifestKey    string `dynamodbav:"manifestKey,omitempty"`

	// Workflow and restore
	ExecutionArn     string `dynamodbav:"executionArn,omitempty"`
	RestoreExpiresAt string `dynamodbav:"restoreExpiresAt,omitempty"`
	FailureReason    string `dynamodbav:"failureReason,omitempty"`
}
