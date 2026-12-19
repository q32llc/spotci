locals {
  service_roles = toset(["controller", "webhook", "gateway"])
  log_arns = {
    for mode, group in aws_cloudwatch_log_group.service :
    mode => "${group.arn}:*"
  }
  state_actions = [
    "dynamodb:GetItem",
    "dynamodb:BatchGetItem",
    "dynamodb:Query",
    "dynamodb:PutItem",
    "dynamodb:DeleteItem",
    "dynamodb:ConditionCheckItem"
  ]
}

resource "aws_iam_role" "service" {
  for_each = local.service_roles
  name     = "${var.pool}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "controller" {
  name = "spotci-controller"
  role = aws_iam_role.service["controller"].name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["logs:CreateLogStream", "logs:PutLogEvents"], Resource = local.log_arns["controller"] },
      {
        Effect    = "Allow"
        Action    = local.state_actions
        Resource  = var.state_table_arn
        Condition = { "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = [var.pool] } }
      },
      { Effect = "Allow", Action = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:SendMessage"], Resource = var.queue_arn },
      { Effect = "Allow", Action = "secretsmanager:GetSecretValue", Resource = var.github_key_secret_arn },
      { Effect = "Allow", Action = ["autoscaling:DescribeAutoScalingGroups", "autoscaling:DescribeScalingActivities", "ec2:DescribeInstances"], Resource = "*" },
      {
        Effect    = "Allow"
        Action    = ["autoscaling:SetDesiredCapacity", "autoscaling:TerminateInstanceInAutoScalingGroup"]
        Resource  = "arn:${var.partition}:autoscaling:${var.region}:${var.account_id}:autoScalingGroup:*:autoScalingGroupName/${var.pool}"
        Condition = { StringEquals = { "autoscaling:ResourceTag/spotci:managed" = "true" } }
      }
    ]
  })
}

resource "aws_iam_role_policy" "webhook" {
  name = "spotci-webhook"
  role = aws_iam_role.service["webhook"].name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["logs:CreateLogStream", "logs:PutLogEvents"], Resource = local.log_arns["webhook"] },
      {
        Effect    = "Allow", Action = local.state_actions, Resource = var.state_table_arn
        Condition = { "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = [var.pool] } }
      },
      { Effect = "Allow", Action = "sqs:SendMessage", Resource = var.queue_arn },
      { Effect = "Allow", Action = "secretsmanager:GetSecretValue", Resource = var.webhook_secret_arn }
    ]
  })
}

resource "aws_iam_role_policy" "gateway" {
  name = "spotci-gateway"
  role = aws_iam_role.service["gateway"].name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["logs:CreateLogStream", "logs:PutLogEvents"], Resource = local.log_arns["gateway"] },
      { Effect = "Allow", Action = "execute-api:Invoke", Resource = local.operator_resources },
      {
        Effect    = "Allow", Action = local.state_actions, Resource = var.state_table_arn
        Condition = { "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["${var.pool}/auth"] } }
      }
    ]
  })
}
