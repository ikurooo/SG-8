resource "aws_api_gateway_rest_api" "api" {
  name = "filestore"
}

# ---------------------------------------------------------------------------
# /uploads, /uploads/{fileId}/urls, /uploads/{fileId}/complete
# ---------------------------------------------------------------------------

resource "aws_api_gateway_resource" "uploads" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "uploads"
}

resource "aws_api_gateway_resource" "upload_file" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.uploads.id
  path_part   = "{fileId}"
}

resource "aws_api_gateway_resource" "upload_urls" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.upload_file.id
  path_part   = "urls"
}

resource "aws_api_gateway_resource" "upload_complete" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.upload_file.id
  path_part   = "complete"
}

locals {
  # All POST routes served by the upload function. To add a route: add it here
  # and add its path to the switch in backend/cmd/upload/main.go.
  upload_routes = {
    create   = aws_api_gateway_resource.uploads.id
    urls     = aws_api_gateway_resource.upload_urls.id
    complete = aws_api_gateway_resource.upload_complete.id
  }
}

resource "aws_api_gateway_method" "upload_post" {
  for_each      = local.upload_routes
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = each.value
  http_method   = "POST"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "upload_post" {
  for_each                = local.upload_routes
  rest_api_id             = aws_api_gateway_rest_api.api.id
  resource_id             = each.value
  http_method             = aws_api_gateway_method.upload_post[each.key].http_method
  integration_http_method = "POST"
  type                    = "AWS_PROXY"
  uri                     = aws_lambda_function.upload.invoke_arn
}

# One permission covers every route of this API.
resource "aws_lambda_permission" "upload_from_api" {
  statement_id  = "AllowApiGatewayInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.upload.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_api_gateway_rest_api.api.execution_arn}/*/*"
}

# CORS preflight for the same routes. The browser sends OPTIONS before a POST
# with a JSON body; a mock integration answers it without calling a Lambda.
resource "aws_api_gateway_method" "upload_options" {
  for_each      = local.upload_routes
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = each.value
  http_method   = "OPTIONS"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "upload_options" {
  for_each    = local.upload_routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value
  http_method = aws_api_gateway_method.upload_options[each.key].http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = "{\"statusCode\": 200}"
  }
}

resource "aws_api_gateway_method_response" "upload_options" {
  for_each    = local.upload_routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value
  http_method = aws_api_gateway_method.upload_options[each.key].http_method
  status_code = "200"

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = true
    "method.response.header.Access-Control-Allow-Headers" = true
    "method.response.header.Access-Control-Allow-Methods" = true
  }
}

resource "aws_api_gateway_integration_response" "upload_options" {
  for_each    = local.upload_routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value
  http_method = aws_api_gateway_method.upload_options[each.key].http_method
  status_code = aws_api_gateway_method_response.upload_options[each.key].status_code

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = "'${var.allowed_origin}'"
    "method.response.header.Access-Control-Allow-Headers" = "'Content-Type'"
    "method.response.header.Access-Control-Allow-Methods" = "'GET,POST,DELETE,OPTIONS'"
  }

  depends_on = [aws_api_gateway_integration.upload_options]
}

# ---------------------------------------------------------------------------
# Deployment and stage. The trigger forces a new deployment whenever a route
# or the function code changes.
# ---------------------------------------------------------------------------

resource "aws_api_gateway_deployment" "api" {
  rest_api_id = aws_api_gateway_rest_api.api.id

  triggers = {
    redeploy = sha1(jsonencode([
      aws_api_gateway_resource.uploads.id,
      aws_api_gateway_resource.upload_file.id,
      aws_api_gateway_resource.upload_urls.id,
      aws_api_gateway_resource.upload_complete.id,
      [for k, m in aws_api_gateway_method.upload_post : m.id],
      [for k, i in aws_api_gateway_integration.upload_post : i.id],
      [for k, m in aws_api_gateway_method.upload_options : m.id],
      [for k, i in aws_api_gateway_integration.upload_options : i.id],
      [for k, r in aws_api_gateway_integration_response.upload_options : r.id],
      aws_lambda_function.upload.source_code_hash,
    ]))
  }

  lifecycle {
    create_before_destroy = true
  }

  depends_on = [
    aws_api_gateway_integration.upload_post,
    aws_api_gateway_integration.upload_options,
    aws_api_gateway_integration_response.upload_options,
  ]
}

resource "aws_api_gateway_stage" "api" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  deployment_id = aws_api_gateway_deployment.api.id
  stage_name    = var.stage_name
}