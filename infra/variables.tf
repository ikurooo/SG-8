variable "lambda_architecture" {
  description = "CPU architecture of the Lambda functions. Must match the binary built by `make build` (the Makefile passes it automatically)."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "s3_public_endpoint" {
  description = "S3 address as seen by the BROWSER. Pre-signed URLs are signed for this host."
  type        = string
  default     = "http://localhost:4566"
}

variable "allowed_origin" {
  description = "Origin of the web app, used for the API's CORS headers."
  type        = string
  default     = "http://localhost:5173"
}

variable "stage_name" {
  description = "API Gateway stage name."
  type        = string
  default     = "dev"
}

variable "restore_state_machine_arn" {
  description = "ARN of the restore workflow (Step Functions). Leave empty until the workflow exists; downloads of compressed files then answer 503."
  type        = string
  default     = ""
}
