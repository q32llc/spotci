variable "pool" {
  type        = string
  description = "Installation name and worker group name."
}

variable "region" {
  type        = string
  description = "AWS region."
}

variable "account_id" {
  type        = string
  description = "AWS account ID."
}

variable "partition" {
  type        = string
  description = "AWS partition."
}

variable "github_org" {
  type        = string
  description = "GitHub organization."
}

variable "github_repository" {
  type        = string
  description = "GitHub repository."
}

variable "github_app_id" {
  type        = string
  description = "GitHub App ID."
}

variable "github_installation_id" {
  type        = number
  description = "GitHub installation ID."
}

variable "github_runner_group_id" {
  type        = number
  description = "GitHub runner group ID."
}

variable "lambda_zip" {
  type        = string
  description = "Lambda bootstrap zip path."
}

variable "max_capacity" {
  type        = number
  description = "Worker hard cap."
}

variable "state_table_name" {
  type        = string
  description = "DynamoDB table name."
}

variable "state_table_arn" {
  type        = string
  description = "DynamoDB table ARN."
}

variable "queue_url" {
  type        = string
  description = "SQS wakeup queue URL."
}

variable "queue_arn" {
  type        = string
  description = "SQS wakeup queue ARN."
}

variable "github_key_secret_arn" {
  type        = string
  description = "Secrets Manager GitHub key ARN."
}

variable "webhook_secret_arn" {
  type        = string
  description = "Secrets Manager webhook secret ARN."
}

variable "worker_role_arn" {
  type        = string
  description = "Worker role ARN."
}

variable "worker_role_name" {
  type        = string
  description = "Worker role name."
}

variable "operator_role_arn" {
  type        = string
  description = "SpotCI operator role ARN."
}

variable "operator_role_name" {
  type        = string
  description = "SpotCI operator role name."
}

variable "gateway_zip" {
  type        = string
  description = "Gateway Lambda bootstrap zip path."
}
variable "operator_email" {
  type        = string
  description = "Allowed browser and MCP operator email."
}
