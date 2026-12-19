module "foundation" {
  source                         = "./foundation"
  pool                           = var.pool
  budget_email                   = var.budget_email
  budget_limit_usd               = var.budget_limit_usd
  protect_state                  = var.protect_state
  force_destroy_artifacts        = var.force_destroy_artifacts
  secret_recovery_days           = var.secret_recovery_days
  operator_trusted_principal_arn = var.operator_trusted_principal_arn
}

module "runtime" {
  source                 = "./runtime"
  pool                   = var.pool
  region                 = var.region
  account_id             = data.aws_caller_identity.current.account_id
  partition              = data.aws_partition.current.partition
  github_org             = var.github_org
  github_repository      = var.github_repository
  github_app_id          = var.github_app_id
  github_installation_id = var.github_installation_id
  github_runner_group_id = var.github_runner_group_id
  lambda_zip             = var.controller_zip
  gateway_zip            = var.gateway_zip
  operator_email         = var.operator_email
  max_capacity           = var.max_capacity
  state_table_name       = module.foundation.state_table_name
  state_table_arn        = module.foundation.state_table_arn
  queue_url              = module.foundation.queue_url
  queue_arn              = module.foundation.queue_arn
  github_key_secret_arn  = module.foundation.github_key_secret_arn
  webhook_secret_arn     = module.foundation.webhook_secret_arn
  worker_role_arn        = module.foundation.worker_role_arn
  worker_role_name       = module.foundation.worker_role_name
  operator_role_arn      = module.foundation.operator_role_arn
  operator_role_name     = module.foundation.operator_role_name
}

module "workers" {
  source                  = "./workers"
  pool                    = var.pool
  worker_ami              = var.worker_ami
  instance_types          = var.instance_types
  max_capacity            = var.max_capacity
  root_volume_gib         = var.root_volume_gib
  subnet_ids              = module.foundation.subnet_ids
  security_group_id       = module.foundation.worker_security_group_id
  worker_instance_profile = module.foundation.worker_instance_profile
  controller_url          = module.runtime.controller_url
  region                  = var.region
}

# The installer verifies that a reserved webhook endpoint belongs to this
# installation before importing it. Ordinary installs create the HTTP API.
import {
  for_each = var.existing_controller_api_id == "" ? {} : { controller = var.existing_controller_api_id }
  to       = module.runtime.aws_apigatewayv2_api.controller
  id       = each.value
}
