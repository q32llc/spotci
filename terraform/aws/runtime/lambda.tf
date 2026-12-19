resource "aws_cloudwatch_log_group" "service" {
  for_each          = local.service_roles
  name              = "/aws/lambda/${var.pool}-${each.key}"
  retention_in_days = 30
}

resource "aws_cloudwatch_event_rule" "reconcile" {
  name                = "${var.pool}-reconcile"
  description         = "Reconcile demand and recover interrupted queue delivery"
  schedule_expression = "rate(1 minute)"
}

locals {
  common_env = {
    PROJECT_ID               = var.account_id
    REGION                   = var.region
    POOL_NAME                = var.pool
    GITHUB_ORG               = var.github_org
    GITHUB_REPOSITORY        = var.github_repository
    GITHUB_APP_ID            = var.github_app_id
    GITHUB_INSTALLATION_ID   = tostring(var.github_installation_id)
    GITHUB_RUNNER_GROUP_ID   = tostring(var.github_runner_group_id)
    SPOTCI_RUNTIME_PROVIDER  = "aws"
    SPOTCI_WORKER_PROVIDER   = "aws"
    SPOTCI_MAX_CAPACITY      = tostring(var.max_capacity)
    CONTROLLER_URL           = aws_apigatewayv2_api.controller.api_endpoint
    TASK_QUEUE               = var.queue_url
    TASK_SERVICE_ACCOUNT     = aws_iam_role.service["controller"].arn
    WORKER_SERVICE_ACCOUNT   = var.worker_role_arn
    API_SERVICE_ACCOUNT      = aws_iam_role.service["gateway"].arn
    MCP_SERVICE_ACCOUNT      = aws_iam_role.service["gateway"].arn
    SPOTCI_AWS_OPERATOR_ROLE = var.operator_role_arn
    SPOTCI_AWS_API_ID        = aws_apigatewayv2_api.controller.id
    SPOTCI_AWS_STATE_TABLE   = var.state_table_name
    SPOTCI_AWS_QUEUE_ARN     = var.queue_arn
    SPOTCI_AWS_SCHEDULE_ARN  = aws_cloudwatch_event_rule.reconcile.arn
    SPOTCI_OPERATOR_EMAIL    = var.operator_email
  }
  secret_env = {
    controller = {
      SPOTCI_AWS_GITHUB_KEY_SECRET_ARN = var.github_key_secret_arn
      GITHUB_PRIVATE_KEY_FILE          = "/tmp/spotci-github-key"
    }
    webhook = {
      SPOTCI_AWS_WEBHOOK_SECRET_ARN = var.webhook_secret_arn
      GITHUB_WEBHOOK_SECRET_FILE    = "/tmp/spotci-webhook-secret"
    }
  }
}

resource "aws_lambda_function" "service" {
  for_each         = toset(["controller", "webhook"])
  function_name    = "${var.pool}-${each.key}"
  role             = aws_iam_role.service[each.key].arn
  filename         = var.lambda_zip
  source_code_hash = filebase64sha256(var.lambda_zip)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["x86_64"]
  memory_size      = 256
  timeout          = each.key == "controller" ? 120 : 30
  publish          = true
  environment {
    variables = merge(local.common_env, local.secret_env[each.key], { MODE = each.key })
  }
  depends_on = [
    aws_cloudwatch_log_group.service,
    aws_iam_role_policy.controller,
    aws_iam_role_policy.webhook
  ]
}

resource "aws_lambda_alias" "service" {
  for_each         = aws_lambda_function.service
  name             = "live"
  function_name    = each.value.function_name
  function_version = each.value.version
}

resource "aws_lambda_event_source_mapping" "reconcile" {
  event_source_arn = var.queue_arn
  function_name    = aws_lambda_alias.service["controller"].arn
  batch_size       = 1
  enabled          = true
  depends_on       = [aws_iam_role_policy.controller]
}

resource "aws_cloudwatch_event_target" "reconcile" {
  rule      = aws_cloudwatch_event_rule.reconcile.name
  target_id = "controller"
  arn       = aws_lambda_alias.service["controller"].arn
}

resource "aws_lambda_permission" "scheduled_reconcile" {
  statement_id  = "InvokeScheduledReconcile"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.service["controller"].function_name
  qualifier     = aws_lambda_alias.service["controller"].name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.reconcile.arn
}
