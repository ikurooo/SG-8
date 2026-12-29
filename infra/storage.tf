locals {
  buckets = ["originals", "compressed", "restored"]
}

resource "aws_s3_bucket" "b" {
  for_each = toset(local.buckets)
  bucket   = each.key
}

# Browser uploads to originals, downloads from originals and restored
resource "aws_s3_bucket_cors_configuration" "browser" {
  for_each = toset(["originals", "restored"])
  bucket   = aws_s3_bucket.b[each.key].id

  cors_rule {
    allowed_origins = ["http://localhost:5173"] # SvelteKit dev server
    allowed_methods = ["GET", "PUT", "HEAD"]
    allowed_headers = ["*"]
    expose_headers  = ["ETag"] # without this, multipart /complete breaks
    max_age_seconds = 3000
  }
}

# ---------------------------------------------------------------------------
# Lifecycle. Each rule needs an id, a filter and a status, or LocalStack rejects
# the configuration with MalformedXML. Do not rely on these firing locally (D1, D7).
# ---------------------------------------------------------------------------

resource "aws_s3_bucket_lifecycle_configuration" "restored" {
  bucket = aws_s3_bucket.b["restored"].id

  rule {
    id     = "expire-restored-copies"
    status = "Enabled"

    filter {}

    expiration {
      days = 1
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "abort_uploads" {
  for_each = toset(["originals", "compressed"])
  bucket   = aws_s3_bucket.b[each.key].id

  rule {
    id     = "abort-incomplete-uploads"
    status = "Enabled"

    filter {}

    abort_incomplete_multipart_upload {
      days_after_initiation = 7
    }
  }
}
