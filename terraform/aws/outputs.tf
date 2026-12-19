output "github_key_secret_arn" {
  value = module.foundation.github_key_secret_arn
}

output "webhook_secret_arn" {
  value = module.foundation.webhook_secret_arn
}

output "operator_role_arn" {
  value = module.foundation.operator_role_arn
}

output "worker_role_arn" {
  value = module.foundation.worker_role_arn
}

output "artifacts_bucket" {
  value = module.foundation.artifacts_bucket
}

output "state_table_name" {
  value = module.foundation.state_table_name
}

output "dead_letter_queue_url" {
  value = module.foundation.dead_letter_queue_url
}

output "queue_url" {
  value = module.foundation.queue_url
}

output "controller_url" {
  value = module.runtime.controller_url
}

output "webhook_url" {
  value = module.runtime.webhook_url
}

output "gateway_url" {
  value = module.runtime.gateway_url
}

output "cognito_user_pool_id" {
  value = module.runtime.cognito_user_pool_id
}

output "cognito_client_id" {
  value = module.runtime.cognito_client_id
}

output "cognito_domain" {
  value = module.runtime.cognito_domain
}

output "pool_name" {
  value = module.workers.pool_name
}

output "launch_template_version" {
  value = module.workers.launch_template_version
}
