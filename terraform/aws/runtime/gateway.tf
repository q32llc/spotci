resource "aws_apigatewayv2_api" "gateway" {
  name          = "${var.pool}-gateway"
  protocol_type = "HTTP"
}

resource "aws_apigatewayv2_stage" "gateway" {
  api_id      = aws_apigatewayv2_api.gateway.id
  name        = "$default"
  auto_deploy = true
  default_route_settings {
    throttling_burst_limit = 50
    throttling_rate_limit  = 25
  }
}

resource "aws_apigatewayv2_integration" "gateway" {
  api_id                 = aws_apigatewayv2_api.gateway.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_alias.gateway.invoke_arn
  payload_format_version = "2.0"
  timeout_milliseconds   = 29000
}

resource "aws_apigatewayv2_route" "gateway" {
  api_id             = aws_apigatewayv2_api.gateway.id
  route_key          = "$default"
  authorization_type = "NONE"
  target             = "integrations/${aws_apigatewayv2_integration.gateway.id}"
}

resource "aws_lambda_permission" "gateway" {
  statement_id  = "InvokePublicGateway"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.gateway.function_name
  qualifier     = aws_lambda_alias.gateway.name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.gateway.execution_arn}/*/*"
}

resource "aws_cognito_user_pool" "operator" {
  name                     = "${var.pool}-operator"
  username_attributes      = ["email"]
  auto_verified_attributes = ["email"]
  admin_create_user_config {
    allow_admin_create_user_only = true
  }
  username_configuration {
    case_sensitive = false
  }
  password_policy {
    minimum_length                   = 14
    require_lowercase                = true
    require_uppercase                = true
    require_numbers                  = true
    require_symbols                  = true
    temporary_password_validity_days = 7
  }
  account_recovery_setting {
    recovery_mechanism {
      name     = "verified_email"
      priority = 1
    }
  }
}

resource "aws_cognito_user_pool_domain" "operator" {
  domain       = "spotci-${substr(sha256("${var.account_id}:${var.region}:${var.pool}"), 0, 24)}"
  user_pool_id = aws_cognito_user_pool.operator.id
}

resource "aws_cognito_user_pool_client" "operator" {
  name                                 = "${var.pool}-operator"
  user_pool_id                         = aws_cognito_user_pool.operator.id
  generate_secret                      = false
  prevent_user_existence_errors        = "ENABLED"
  supported_identity_providers         = ["COGNITO"]
  allowed_oauth_flows_user_pool_client = true
  allowed_oauth_flows                  = ["code"]
  allowed_oauth_scopes                 = ["openid", "email"]
  callback_urls = [
    "${aws_apigatewayv2_api.gateway.api_endpoint}/console/oauth/callback",
    "${aws_apigatewayv2_api.gateway.api_endpoint}/oauth/provider/callback"
  ]
  logout_urls = [aws_apigatewayv2_api.gateway.api_endpoint]
}

resource "aws_lambda_function" "gateway" {
  function_name    = "${var.pool}-gateway"
  role             = aws_iam_role.service["gateway"].arn
  filename         = var.gateway_zip
  source_code_hash = filebase64sha256(var.gateway_zip)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["x86_64"]
  memory_size      = 256
  timeout          = 30
  publish          = true
  environment {
    variables = {
      PROJECT_ID               = var.account_id
      REGION                   = var.region
      POOL_NAME                = var.pool
      SPOTCI_RUNTIME_PROVIDER  = "aws"
      SPOTCI_AWS_API_ID        = aws_apigatewayv2_api.gateway.id
      SPOTCI_AWS_STATE_TABLE   = var.state_table_name
      SPOTCI_AWS_AUTH_POOL     = "${var.pool}/auth"
      SPOTCI_AWS_OPERATOR_ROLE = var.operator_role_arn
      CONTROLLER_URL           = aws_apigatewayv2_api.controller.api_endpoint
      CONSOLE_URL              = aws_apigatewayv2_api.gateway.api_endpoint
      MCP_ORIGIN               = aws_apigatewayv2_api.gateway.api_endpoint
      COGNITO_ISSUER           = "https://cognito-idp.${var.region}.amazonaws.com/${aws_cognito_user_pool.operator.id}"
      COGNITO_DOMAIN           = "https://${aws_cognito_user_pool_domain.operator.domain}.auth.${var.region}.amazoncognito.com"
      COGNITO_CLIENT_ID        = aws_cognito_user_pool_client.operator.id
      SPOTCI_OPERATOR_EMAIL    = var.operator_email
      MCP_ALLOWED_EMAIL        = var.operator_email
    }
  }
  depends_on = [aws_cloudwatch_log_group.service, aws_iam_role_policy.gateway]
}

resource "aws_lambda_alias" "gateway" {
  name             = "live"
  function_name    = aws_lambda_function.gateway.function_name
  function_version = aws_lambda_function.gateway.version
}

resource "aws_cognito_user" "operator" {
  user_pool_id = aws_cognito_user_pool.operator.id
  username     = var.operator_email
  attributes = {
    email          = var.operator_email
    email_verified = "true"
  }
  desired_delivery_mediums = ["EMAIL"]
}
