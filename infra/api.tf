resource "aws_api_gateway_rest_api" "api" {
  name = "filestore"
}

# ---------------------------------------------------------------------------
# /uploads
# ---------------------------------------------------------------------------

resource "aws_api_gateway_resource" "uploads" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "uploads"
}

resource "aws_api_gateway_method" "uploads_post" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = aws_api_gateway_resource.uploads.id
  http_method   = "POST"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "uploads_post" {
  rest_api_id             = aws_api_gateway_rest_api.api.id
  resource_id             = aws_api_gateway_resource.uploads.id
  http_method             = aws_api_gateway_method.uploads_post.http_method
  integration_http_method = "POST"
  type                    = "AWS_PROXY"
  uri                     = aws_lambda_function.upload.invoke_arn
}

resource "aws_lambda_permission" "upload_from_api" {
  statement_id  = "AllowApiGatewayInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.upload.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_api_gateway_rest_api.api.execution_arn}/*/*"
}

# CORS preflight for /uploads. The browser sends OPTIONS before a POST with a
# JSON body. A mock integration answers it without calling a Lambda.
resource "aws_api_gateway_method" "uploads_options" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = aws_api_gateway_resource.uploads.id
  http_method   = "OPTIONS"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "uploads_options" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.uploads.id
  http_method = aws_api_gateway_method.uploads_options.http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = "{\"statusCode\": 200}"
  }
}

resource "aws_api_gateway_method_response" "uploads_options" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.uploads.id
  http_method = aws_api_gateway_method.uploads_options.http_method
  status_code = "200"

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = true
    "method.response.header.Access-Control-Allow-Headers" = true
    "method.response.header.Access-Control-Allow-Methods" = true
  }
}

resource "aws_api_gateway_integration_response" "uploads_options" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.uploads.id
  http_method = aws_api_gateway_method.uploads_options.http_method
  status_code = aws_api_gateway_method_response.uploads_options.status_code

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = "'${var.allowed_origin}'"
    "method.response.header.Access-Control-Allow-Headers" = "'Content-Type'"
    "method.response.header.Access-Control-Allow-Methods" = "'GET,POST,DELETE,OPTIONS'"
  }

  depends_on = [aws_api_gateway_integration.uploads_options]
}

# ---------------------------------------------------------------------------
# Deployment and stage. The trigger forces a new deployment whenever a route
# changes; add every new method/integration to the list below.
# ---------------------------------------------------------------------------

resource "aws_api_gateway_deployment" "api" {
  rest_api_id = aws_api_gateway_rest_api.api.id

  triggers = {
    redeploy = sha1(jsonencode([
      aws_api_gateway_resource.uploads.id,
      aws_api_gateway_method.uploads_post.id,
      aws_api_gateway_integration.uploads_post.id,
      aws_lambda_function.upload.source_code_hash,
      aws_api_gateway_method.uploads_options.id,
      aws_api_gateway_integration.uploads_options.id,
      aws_api_gateway_integration_response.uploads_options.id,
    ]))
  }

  lifecycle {
    create_before_destroy = true
  }

  depends_on = [
    aws_api_gateway_integration.uploads_post,
    aws_api_gateway_integration.uploads_options,
  ]
}

resource "aws_api_gateway_stage" "api" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  deployment_id = aws_api_gateway_deployment.api.id
  stage_name    = var.stage_name
}