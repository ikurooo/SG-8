package compression

import (
	"context"
	"time"
)

type InspectInput struct {
	FileID string `json:"fileId"`
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Size   int64  `json:"size"`
}

type InspectOutput struct {
	Compressible bool   `json:"compressible"`
	Engine       string `json:"engine,omitempty"`
	Level        int    `json:"level,omitempty"`
}

func (s *Service) Inspect(ctx context.Context, in InspectInput) (InspectOutput, error) {
	if in.FileID == "" || in.Key == "" || in.Size < 0 {
		return InspectOutput{}, invalid("fileId, key and a non-negative size are required")
	}
	if err := ValidateEngine(s.Engine, s.Level); err != nil {
		return InspectOutput{}, err
	}
	if in.Size == 0 {
		return InspectOutput{}, nil
	}
	bucket := in.Bucket
	if bucket == "" {
		bucket = s.Originals
	}

	t := telemetry{fileID: in.FileID, operation: "inspect", engine: s.Engine, level: s.Level}
	began := time.Now()
	sample, err := s.read(ctx, bucket, in.Key, 0, min(in.Size, SampleSize))
	if err != nil {
		return InspectOutput{}, err
	}
	t.read, t.bytesIn = time.Since(began), len(sample)

	out := InspectOutput{}
	if compressedFormat(sample) == "" {
		began = time.Now()
		packed, err := compress(sample, s.Engine, s.Level)
		if err != nil {
			return InspectOutput{}, err
		}
		t.process, t.bytesOut = time.Since(began), len(packed)
		if 1-float64(len(packed))/float64(len(sample)) >= minSaving {
			out = InspectOutput{Compressible: true, Engine: s.Engine, Level: s.Level}
		}
	}
	s.record(t)
	return out, nil
}
