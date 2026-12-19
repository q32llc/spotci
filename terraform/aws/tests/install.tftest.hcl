mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws" }
  }
  mock_data "aws_region" {
    defaults = { region = "us-east-1" }
  }
  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_ami" {
    defaults = { id = "ami-0123456789abcdef0", root_device_name = "/dev/sda1" }
  }
}

run "clean_install" {
  command = plan
  variables {
    account_id                     = "123456789012"
    region                         = "us-east-1"
    pool                           = "spotci-aws-verification"
    github_org                     = "example"
    github_repository              = "example/private-ci"
    github_app_id                  = "100"
    github_installation_id         = 200
    github_runner_group_id         = 1
    operator_trusted_principal_arn = "arn:aws:iam::123456789012:role/installation"
    operator_email                 = "operator@example.com"
    controller_zip                 = "versions.tf"
    gateway_zip                    = "versions.tf"
    worker_ami                     = "ami-0123456789abcdef0"
    max_capacity                   = 2
    budget_email                   = "operator@example.com"
  }
  assert {
    condition     = output.pool_name == "spotci-aws-verification"
    error_message = "The installed worker pool must have the expected identity."
  }
  assert {
    condition     = can(regex("^https://spotci-[0-9a-f]{24}\\.auth\\.us-east-1\\.amazoncognito\\.com$", output.cognito_domain))
    error_message = "The managed login prefix must exclude reserved Cognito words and identify the installation."
  }
}

run "spot_and_identity_defaults" {
  command = plan
  module {
    source = "./workers"
  }
  variables {
    pool                    = "spotci-verification"
    region                  = "us-east-1"
    worker_ami              = "ami-0123456789abcdef0"
    max_capacity            = 2
    instance_types          = ["m6i.large", "m6a.large"]
    root_volume_gib         = 30
    subnet_ids              = ["subnet-0123456789abcdef0", "subnet-0123456789abcdef1"]
    security_group_id       = "sg-0123456789abcdef0"
    worker_instance_profile = "spotci-verification-worker"
    controller_url          = "https://controller.example.com"
  }
  assert {
    condition = (
      aws_autoscaling_group.worker.desired_capacity == 0 &&
      aws_autoscaling_group.worker.min_size == 0 &&
      aws_autoscaling_group.worker.max_size == 2 &&
      aws_autoscaling_group.worker.mixed_instances_policy[0].instances_distribution[0].on_demand_percentage_above_base_capacity == 0 &&
      aws_autoscaling_group.worker.mixed_instances_policy[0].instances_distribution[0].on_demand_base_capacity == 0 &&
      !aws_autoscaling_group.worker.capacity_rebalance &&
      contains(aws_autoscaling_group.worker.suspended_processes, "AZRebalance")
    )
    error_message = "The worker group must start at zero and admit only capped Spot capacity."
  }
  assert {
    condition = (
      aws_launch_template.worker.metadata_options[0].http_tokens == "required" &&
      aws_launch_template.worker.metadata_options[0].http_put_response_hop_limit == 1 &&
      aws_launch_template.worker.metadata_options[0].http_protocol_ipv6 == "disabled"
    )
    error_message = "The worker launch template must enforce IMDSv2 isolation."
  }
}
