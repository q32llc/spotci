variable "pool" {
  type        = string
  description = "Installation name."
}

variable "budget_email" {
  type        = string
  description = "Budget notification email or empty."
}

variable "budget_limit_usd" {
  type        = number
  description = "Monthly alert amount."
}

variable "protect_state" {
  type        = bool
  description = "Protect DynamoDB from deletion."
}

variable "force_destroy_artifacts" {
  type        = bool
  description = "Permit artifact bucket deletion with objects."
}

variable "secret_recovery_days" {
  type        = number
  description = "Secrets recovery window."
}

variable "operator_trusted_principal_arn" {
  type        = string
  description = "Existing IAM principal allowed to assume operator role."
}
