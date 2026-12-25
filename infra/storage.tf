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
    allowed_origins = ["http://localhost:5173"]   # SvelteKit dev server
    allowed_methods = ["GET", "PUT", "HEAD"]
    allowed_headers = ["*"]
    expose_headers  = ["ETag"]                    # without this, multipart /complete breaks
    max_age_seconds = 3000
  }
}
