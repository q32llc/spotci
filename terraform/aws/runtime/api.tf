resource "aws_apigatewayv2_api" "controller" {
  name          = "${var.pool}-controller"
  protocol_type = "HTTP"
  tags          = { "spotci:managed" = "true", "spotci:pool" = var.pool }
}

resource "aws_apigatewayv2_stage" "controller" {
  api_id      = aws_apigatewayv2_api.controller.id
  name        = "$default"
  auto_deploy = true
  default_route_settings {
    throttling_burst_limit = 50
    throttling_rate_limit  = 25
  }
}

resource "aws_apigatewayv2_integration" "webhook" {
  api_id                 = aws_apigatewayv2_api.controller.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_alias.service["webhook"].invoke_arn
  payload_format_version = "2.0"
  timeout_milliseconds   = 29000
}

resource "aws_apigatewayv2_integration" "controller" {
  api_id                 = aws_apigatewayv2_api.controller.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_alias.service["controller"].invoke_arn
  payload_format_version = "2.0"
  timeout_milliseconds   = 29000
}

resource "aws_apigatewayv2_route" "webhook" {
  api_id             = aws_apigatewayv2_api.controller.id
  route_key          = "POST /webhooks/github"
  authorization_type = "NONE"
  target             = "integrations/${aws_apigatewayv2_integration.webhook.id}"
}

resource "aws_apigatewayv2_route" "controller" {
  for_each           = toset(["GET /health", "POST /v1/worker/events", "ANY /v1/{proxy+}"])
  api_id             = aws_apigatewayv2_api.controller.id
  route_key          = each.key
  authorization_type = "AWS_IAM"
  target             = "integrations/${aws_apigatewayv2_integration.controller.id}"
}

resource "aws_lambda_permission" "webhook" {
  statement_id  = "InvokeGithubWebhook"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.service["webhook"].function_name
  qualifier     = aws_lambda_alias.service["webhook"].name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.controller.execution_arn}/*/POST/webhooks/github"
}

resource "aws_lambda_permission" "controller" {
  statement_id  = "InvokeControllerAPI"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.service["controller"].function_name
  qualifier     = aws_lambda_alias.service["controller"].name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.controller.execution_arn}/*/*/*"
}

locals {
  operator_routes = [
    "GET/health",
    "GET/v1/doctor",
    "GET/v1/whoami",
    "GET/v1/fleet",
    "GET/v1/jobs",
    "GET/v1/jobs/*",
    "GET/v1/runners",
    "GET/v1/runners/*",
    "GET/v1/pools",
    "GET/v1/pools/*",
    "GET/v1/operations/*",
    "GET/v1/audit",
    "POST/v1/operations/preview",
    "POST/v1/operations/commit"
  ]
  operator_resources = [for route in local.operator_routes : "${aws_apigatewayv2_api.controller.execution_arn}/*/${route}"]
}

resource "aws_iam_role_policy" "worker_invoke" {
  name = "spotci-worker-api"
  role = var.worker_role_name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "execute-api:Invoke"
      Resource = "${aws_apigatewayv2_api.controller.execution_arn}/*/POST/v1/worker/events"
    }]
  })
}

resource "aws_iam_role_policy" "operator_invoke" {
  name = "spotci-operator-api"
  role = var.operator_role_name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "execute-api:Invoke"
      Resource = local.operator_resources
    }]
  })
}
