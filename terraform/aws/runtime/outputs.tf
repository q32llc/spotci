output "controller_url" {
  value = aws_apigatewayv2_api.controller.api_endpoint
}
output "webhook_url" {
  value = "${aws_apigatewayv2_api.controller.api_endpoint}/webhooks/github"
}
output "gateway_url" {
  value = aws_apigatewayv2_api.gateway.api_endpoint
}
output "cognito_user_pool_id" {
  value = aws_cognito_user_pool.operator.id
}
output "cognito_client_id" {
  value = aws_cognito_user_pool_client.operator.id
}
output "cognito_domain" {
  value = "https://${aws_cognito_user_pool_domain.operator.domain}.auth.${var.region}.amazoncognito.com"
}
