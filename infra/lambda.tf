# ---------------------------------------------------------------------------
# IAM: one role shared by the API functions for now. Split per function later.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "api" {
  name               = "api-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

data "aws_iam_policy_document" "api" {
  statement {
    sid = "FilesTable"
    actions = [
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:DeleteItem",
      "dynamodb:Scan",
    ]
    resources = [aws_dynamodb_table.files.arn]
  }

  # Pre-signed URLs carry the permissions of this role, so it needs s3:PutObject
  # for UploadPart.
  statement {
    sid = "Objects"
    actions = [
      "s3:GetObject",
      "s3:PutObject",
      "s3:DeleteObject",
      "s3:AbortMultipartUpload",
      "s3:ListMultipartUploadParts",
    ]
    resources = [for b in aws_s3_bucket.b : "${b.arn}/*"]
  }

  statement {
    sid       = "Buckets"
    actions   = ["s3:ListBucket", "s3:ListBucketMultipartUploads"]
    resources = [for b in aws_s3_bucket.b : b.arn]
  }

  # Start the restore workflow and stop running workflows when a file is deleted.
  statement {
    sid       = "Workflows"
    actions   = ["states:StartExecution", "states:StopExecution"]
    resources = ["*"]
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:*:*:*"]
  }
}

resource "aws_iam_role_policy" "api" {
  name   = "api-lambda"
  role   = aws_iam_role.api.id
  policy = data.aws_iam_policy_document.api.json
}

# ---------------------------------------------------------------------------
# Functions. The zip files are created by `make build` (see Makefile), one per
# folder in backend/cmd. LocalStack injects AWS_ENDPOINT_URL into the function
# itself, so only the browser-facing S3 address is set here.
# ---------------------------------------------------------------------------

locals {
  function_names = toset(["upload", "files", "download"])

  common_env = {
    TABLE_NAME         = aws_dynamodb_table.files.name
    BUCKET_ORIGINALS   = aws_s3_bucket.b["originals"].bucket
    BUCKET_COMPRESSED  = aws_s3_bucket.b["compressed"].bucket
    BUCKET_RESTORED    = aws_s3_bucket.b["restored"].bucket
    S3_PUBLIC_ENDPOINT = var.s3_public_endpoint
    ALLOWED_ORIGIN     = var.allowed_origin
  }
}

resource "aws_lambda_function" "fn" {
  for_each = local.function_names

  function_name    = each.key
  role             = aws_iam_role.api.arn
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = [var.lambda_architecture]
  filename         = "${path.module}/../backend/build/${each.key}.zip"
  source_code_hash = filebase64sha256("${path.module}/../backend/build/${each.key}.zip")
  timeout          = 30
  memory_size      = 512

  environment {
    variables = merge(
      local.common_env,
      # only the functions that can start a restore need the workflow
      each.key == "upload" ? {} : { RESTORE_STATE_MACHINE_ARN = var.restore_state_machine_arn },
    )
  }
}
