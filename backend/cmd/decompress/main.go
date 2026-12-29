package main

import (
	"context"

	"github.com/aws/aws-lambda-go/lambda"

	"filestore/internal/wire"
)

func main() {
	lambda.Start(wire.CompressionService(context.Background()).Decompress)
}
