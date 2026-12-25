# ---------------------------------------------------------------------------
# Compression engines: inspect, compress and decompress. The workflows that call
# them use aws_lambda_function.compression["<name>"].arn.
# ---------------------------------------------------------------------------

variable "compression_engine" {
  description = "Engine for new compression jobs."
  type        = string
  default     = "zstd"

  validation {
    condition     = contains(["zstd", "gzip"], var.compression_engine)
    error_message = "compression_engine must be zstd or gzip."
  }
}

variable "compression_level" {
  description = "Compression level: 1-22 for zstd, 1-9 for gzip."
  type        = number
  default     = 3
}

variable "worker_memory_mb" {
  description = "Memory of the compression functions. It must hold a chunk and its compressed form."
  type        = number
  default     = 1769
}

resource "aws_iam_role" "compression" {
  name               = "compression-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

data "aws_iam_policy_document" "compression" {
  statement {
    sid       = "ReadRecords"
    actions   = ["dynamodb:GetItem"]
    resources = [aws_dynamodb_table.files.arn]
  }

  statement {
    sid       = "ReadObjects"
    actions   = ["s3:GetObject"]
    resources = [for n in ["originals", "compressed"] : "${aws_s3_bucket.b[n].arn}/*"]
  }

  statement {
    sid       = "WriteObjects"
    actions   = ["s3:PutObject"]
    resources = [for n in ["compressed", "restored"] : "${aws_s3_bucket.b[n].arn}/*"]
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:*:*:*"]
  }
}

resource "aws_iam_role_policy" "compression" {
  name   = "compression-lambda"
  role   = aws_iam_role.compression.id
  policy = data.aws_iam_policy_document.compression.json
}

resource "aws_lambda_function" "compression" {
  for_each = toset(["inspect", "compress", "decompress"])

  function_name    = each.key
  role             = aws_iam_role.compression.arn
  runtime          = "provided.al2023"
  handler          = "bootstrap"
  architectures    = [var.lambda_architecture]
  filename         = "${path.module}/../backend/build/${each.key}.zip"
  source_code_hash = filebase64sha256("${path.module}/../backend/build/${each.key}.zip")
  timeout          = 900
  memory_size      = var.worker_memory_mb

  environment {
    variables = {
      TABLE_NAME         = aws_dynamodb_table.files.name
      BUCKET_ORIGINALS   = aws_s3_bucket.b["originals"].bucket
      BUCKET_COMPRESSED  = aws_s3_bucket.b["compressed"].bucket
      BUCKET_RESTORED    = aws_s3_bucket.b["restored"].bucket
      COMPRESSION_ENGINE = var.compression_engine
      COMPRESSION_LEVEL  = tostring(var.compression_level)
    }
  }
}
