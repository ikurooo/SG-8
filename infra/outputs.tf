output "api_url" {
  description = "Base URL of the API on LocalStack"
  value       = "http://localhost:4566/restapis/${aws_api_gateway_rest_api.api.id}/${var.stage_name}/_user_request_"
}
