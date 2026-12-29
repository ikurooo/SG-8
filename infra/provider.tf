terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

provider "aws" {
  region                      = "eu-central-1"
  access_key                  = "test"
  secret_key                  = "test"
  s3_use_path_style           = true
  skip_credentials_validation = true
  skip_metadata_api_check     = true
  skip_requesting_account_id  = true

  endpoints {
    s3            = "http://localhost:4566"
    dynamodb      = "http://localhost:4566"
    lambda        = "http://localhost:4566"
    apigateway    = "http://localhost:4566"
    stepfunctions = "http://localhost:4566"
    events        = "http://localhost:4566"
    sqs           = "http://localhost:4566"
    iam           = "http://localhost:4566"
  }
}
