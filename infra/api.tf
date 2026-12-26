resource "aws_api_gateway_rest_api" "api" {
  name = "filestore"
}

# ---------------------------------------------------------------------------
# Resources (the URL tree)
#
#   /uploads
#   /uploads/{fileId}/urls
#   /uploads/{fileId}/complete
#   /files
#   /files/{fileId}
#   /files/{fileId}/download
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

resource "aws_api_gateway_resource" "files" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "files"
}

resource "aws_api_gateway_resource" "file_item" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.files.id
  path_part   = "{fileId}"
}

resource "aws_api_gateway_resource" "file_download" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.file_item.id
  path_part   = "download"
}

# ---------------------------------------------------------------------------
# Routes. To add one: add it here and handle its path in the function's main.go.
# Every route gets its method, a Lambda proxy integration and CORS preflight.
# ---------------------------------------------------------------------------

locals {
  routes = {
    upload_create   = { resource = aws_api_gateway_resource.uploads.id, method = "POST", fn = "upload" }
    upload_urls     = { resource = aws_api_gateway_resource.upload_urls.id, method = "POST", fn = "upload" }
    upload_complete = { resource = aws_api_gateway_resource.upload_complete.id, method = "POST", fn = "upload" }
    files_list      = { resource = aws_api_gateway_resource.files.id, method = "GET", fn = "files" }
    files_delete    = { resource = aws_api_gateway_resource.file_item.id, method = "DELETE", fn = "files" }
    files_download  = { resource = aws_api_gateway_resource.file_download.id, method = "GET", fn = "download" }
  }
}

resource "aws_api_gateway_method" "route" {
  for_each      = local.routes
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = each.value.resource
  http_method   = each.value.method
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "route" {
  for_each                = local.routes
  rest_api_id             = aws_api_gateway_rest_api.api.id
  resource_id             = each.value.resource
  http_method             = aws_api_gateway_method.route[each.key].http_method
  integration_http_method = "POST" # API Gateway always calls Lambda with POST
  type                    = "AWS_PROXY"
  uri                     = aws_lambda_function.fn[each.value.fn].invoke_arn
}

# One permission per function covers every route of this API.
resource "aws_lambda_permission" "from_api" {
  for_each      = aws_lambda_function.fn
  statement_id  = "AllowApiGatewayInvoke"
  action        = "lambda:InvokeFunction"
  function_name = each.value.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_api_gateway_rest_api.api.execution_arn}/*/*"
}

# CORS preflight. The browser sends OPTIONS before a request with a JSON body or
# a non-simple method; a mock integration answers it without calling a Lambda.
resource "aws_api_gateway_method" "options" {
  for_each      = local.routes
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = each.value.resource
  http_method   = "OPTIONS"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "options" {
  for_each    = local.routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value.resource
  http_method = aws_api_gateway_method.options[each.key].http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = "{\"statusCode\": 200}"
  }
}

resource "aws_api_gateway_method_response" "options" {
  for_each    = local.routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value.resource
  http_method = aws_api_gateway_method.options[each.key].http_method
  status_code = "200"

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = true
    "method.response.header.Access-Control-Allow-Headers" = true
    "method.response.header.Access-Control-Allow-Methods" = true
  }
}

resource "aws_api_gateway_integration_response" "options" {
  for_each    = local.routes
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = each.value.resource
  http_method = aws_api_gateway_method.options[each.key].http_method
  status_code = aws_api_gateway_method_response.options[each.key].status_code

  response_parameters = {
    "method.response.header.Access-Control-Allow-Origin"  = "'${var.allowed_origin}'"
    "method.response.header.Access-Control-Allow-Headers" = "'Content-Type'"
    "method.response.header.Access-Control-Allow-Methods" = "'${each.value.method},OPTIONS'"
  }

  depends_on = [aws_api_gateway_integration.options]
}

# ---------------------------------------------------------------------------
# Deployment and stage. The trigger forces a new deployment whenever a route or
# the code of a function changes.
# ---------------------------------------------------------------------------

resource "aws_api_gateway_deployment" "api" {
  rest_api_id = aws_api_gateway_rest_api.api.id

  triggers = {
    redeploy = sha1(jsonencode([
      [for k, m in aws_api_gateway_method.route : m.id],
      [for k, i in aws_api_gateway_integration.route : i.id],
      [for k, m in aws_api_gateway_method.options : m.id],
      [for k, i in aws_api_gateway_integration.options : i.id],
      [for k, r in aws_api_gateway_integration_response.options : r.id],
      [for k, f in aws_lambda_function.fn : f.source_code_hash],
    ]))
  }

  lifecycle {
    create_before_destroy = true
  }

  depends_on = [
    aws_api_gateway_integration.route,
    aws_api_gateway_integration.options,
    aws_api_gateway_integration_response.options,
  ]
}

resource "aws_api_gateway_stage" "api" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  deployment_id = aws_api_gateway_deployment.api.id
  stage_name    = var.stage_name
}
