variable "region" {
  type        = string
  description = "AWS region for control plane and workers."
}

variable "pool" {
  type        = string
  description = "Installation identifier and ASG name."
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,39}$", var.pool))
    error_message = "Pool must be 3–40 lowercase letters, digits or hyphens and start with a letter."
  }
  default = "spotci"
}

variable "github_org" {
  type        = string
  description = "GitHub organization."
}

variable "github_repository" {
  type        = string
  description = "Full private GitHub repository name."
}

variable "github_app_id" {
  type        = string
  description = "GitHub App ID."
}

variable "github_installation_id" {
  type        = number
  description = "GitHub App installation ID."
}

variable "github_runner_group_id" {
  type        = number
  description = "GitHub runner group ID."
}

variable "operator_trusted_principal_arn" {
  type        = string
  description = "Existing IAM principal allowed to assume the dedicated operator role."
}

variable "controller_zip" {
  type        = string
  description = "Signed release bootstrap zip for Lambda Linux x86-64."
}

variable "worker_ami" {
  type        = string
  description = "Pinned Linux x86-64 AMI with SpotCI supervisor and GitHub runner installed."
}

variable "instance_types" {
  type        = list(string)
  description = "Eligible x86-64 instances of equivalent size."
  default     = ["m6i.large", "m6a.large", "m5.large"]
}

variable "max_capacity" {
  type        = number
  description = "Hard fleet capacity ceiling (1-20)."
  default     = 2
}

variable "budget_email" {
  type        = string
  description = "Email for optional monthly AWS budget notifications."
  default     = ""
}

variable "budget_limit_usd" {
  type        = number
  description = "Monthly budget notification threshold in USD (alerts, no enforcement)."
  default     = 50
}

variable "protect_state" {
  type        = bool
  description = "Protect DynamoDB from deletion. Disable deliberately for full uninstall."
  default     = true
}

variable "force_destroy_artifacts" {
  type        = bool
  description = "Permit deleting retained artifacts during full uninstall."
  default     = false
}

variable "root_volume_gib" {
  type        = number
  description = "Encrypted root volume size for each worker."
  default     = 30
}

variable "secret_recovery_days" {
  type        = number
  description = "Secrets Manager recovery window in days; 0 requests immediate deletion."
  default     = 7
}

variable "gateway_zip" {
  type        = string
  description = "Signed release bootstrap zip for the console and MCP gateway."
}

variable "operator_email" {
  type        = string
  description = "Allowed operator email for the admin-created Cognito account."
  validation {
    condition     = can(regex("^[^@ ]+@[^@ ]+[.][^@ ]+$", var.operator_email))
    error_message = "An operator email address is required."
  }
}
variable "account_id" {
  type        = string
  description = "Expected AWS caller account verified by installer preflight."
  validation {
    condition     = can(regex("^[0-9]{12}$", var.account_id))
    error_message = "The AWS account ID must have 12 digits."
  }
}

variable "existing_controller_api_id" {
  type        = string
  description = "Optional empty HTTP API reserved for the GitHub App webhook before installation."
  default     = ""
  validation {
    condition     = var.existing_controller_api_id == "" || can(regex("^[a-z0-9]{10}$", var.existing_controller_api_id))
    error_message = "The reserved HTTP API ID must be 10 lowercase letters or digits."
  }
}
