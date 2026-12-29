# ---------------------------------------------------------------------------
# Trigger: an Object Created event in originals starts the compression workflow.
# EventBridge rather than an S3 notification, because it can start Step Functions
# directly and takes a dead-letter queue. Inert until the workflow exists.
# ---------------------------------------------------------------------------

variable "compression_state_machine_arn" {
  description = "ARN of the compression workflow (Step Functions). Leave empty until the workflow exists; uploads then stay UPLOADED."
  type        = string
  default     = ""
}

locals {
  trigger_enabled = var.compression_state_machine_arn == "" ? 0 : 1
}

# Always on, so the path to the bus can be tested before the workflow exists.
resource "aws_s3_bucket_notification" "originals" {
  bucket      = aws_s3_bucket.b["originals"].id
  eventbridge = true
}

# ---------------------------------------------------------------------------
# Dead-letter queue for events that could not start the workflow. The reason
# arrives as message attributes; LocalStack 4.x accepts the config and ignores it.
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "trigger_dlq" {
  name                      = "compression-trigger-dlq"
  message_retention_seconds = 1209600 # 14 days, the AWS maximum
}

data "aws_iam_policy_document" "trigger_dlq" {
  statement {
    sid     = "FromEventBridge"
    actions = ["sqs:SendMessage"]
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
    resources = [aws_sqs_queue.trigger_dlq.arn]
  }
}

resource "aws_sqs_queue_policy" "trigger_dlq" {
  queue_url = aws_sqs_queue.trigger_dlq.id
  policy    = data.aws_iam_policy_document.trigger_dlq.json
}

# ---------------------------------------------------------------------------
# IAM: EventBridge starts the workflow with this role.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "trigger_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "trigger" {
  name               = "compression-trigger"
  assume_role_policy = data.aws_iam_policy_document.trigger_assume.json
}

data "aws_iam_policy_document" "trigger" {
  statement {
    sid       = "StartCompression"
    actions   = ["states:StartExecution"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "trigger" {
  name   = "compression-trigger"
  role   = aws_iam_role.trigger.id
  policy = data.aws_iam_policy_document.trigger.json
}

# ---------------------------------------------------------------------------
# Rule and target. Not matched on detail.reason: LocalStack and AWS spell it
# differently for multipart uploads.
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "compression" {
  count       = local.trigger_enabled
  name        = "compression-trigger"
  description = "Object Created in originals starts the compression workflow"

  event_pattern = jsonencode({
    source        = ["aws.s3"]
    "detail-type" = ["Object Created"]
    detail = {
      bucket = {
        name = [aws_s3_bucket.b["originals"].bucket]
      }
    }
  })
}

resource "aws_cloudwatch_event_target" "compression" {
  count    = local.trigger_enabled
  rule     = aws_cloudwatch_event_rule.compression[0].name
  arn      = var.compression_state_machine_arn
  role_arn = aws_iam_role.trigger.arn

  # The key of originals/{fileId} is the fileId itself.
  input_transformer {
    input_paths = {
      fileId = "$.detail.object.key"
      bucket = "$.detail.bucket.name"
      key    = "$.detail.object.key"
      size   = "$.detail.object.size"
    }

    input_template = <<-JSON
      {
        "fileId": "<fileId>",
        "bucket": "<bucket>",
        "key": "<key>",
        "size": <size>
      }
    JSON
  }

  retry_policy {
    maximum_event_age_in_seconds = 3600
    maximum_retry_attempts       = 3
  }

  dead_letter_config {
    arn = aws_sqs_queue.trigger_dlq.arn
  }
}
