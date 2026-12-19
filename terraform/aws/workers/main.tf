data "aws_ami" "worker" {
  owners = ["self"]
  filter {
    name   = "image-id"
    values = [var.worker_ami]
  }
  filter {
    name   = "architecture"
    values = ["x86_64"]
  }
  filter {
    name   = "state"
    values = ["available"]
  }
}

resource "aws_launch_template" "worker" {
  name                   = "${var.pool}-worker"
  image_id               = data.aws_ami.worker.id
  instance_type          = var.instance_types[0]
  update_default_version = true

  iam_instance_profile {
    name = var.worker_instance_profile
  }
  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_protocol_ipv6          = "disabled"
    instance_metadata_tags      = "disabled"
  }
  network_interfaces {
    associate_public_ip_address = true
    delete_on_termination       = true
    security_groups             = [var.security_group_id]
  }
  block_device_mappings {
    device_name = data.aws_ami.worker.root_device_name
    ebs {
      volume_size           = var.root_volume_gib
      volume_type           = "gp3"
      encrypted             = true
      delete_on_termination = true
    }
  }

  user_data = base64encode(<<-SCRIPT
    #!/bin/bash
    set -euo pipefail
    install -d -m 0700 /etc/spotci
    cat > /etc/spotci/worker.env <<'ENV'
    SPOTCI_WORKER_PROVIDER=aws
    SPOTCI_CONTROLLER_URL=${var.controller_url}
    SPOTCI_CONTROLLER_REGION=${var.region}
    ENV
    chmod 0600 /etc/spotci/worker.env
    systemctl enable --now spotci-supervisor.service
  SCRIPT
  )

  tag_specifications {
    resource_type = "instance"
    tags = {
      Name             = "${var.pool}-worker"
      "spotci:managed" = "true"
      "spotci:pool"    = var.pool
    }
  }
  tag_specifications {
    resource_type = "volume"
    tags = {
      Name             = "${var.pool}-worker"
      "spotci:managed" = "true"
      "spotci:pool"    = var.pool
    }
  }
}

resource "aws_autoscaling_group" "worker" {
  name                      = var.pool
  min_size                  = 0
  desired_capacity          = 0
  max_size                  = var.max_capacity
  health_check_type         = "EC2"
  health_check_grace_period = 120
  capacity_rebalance        = false
  suspended_processes       = ["AZRebalance"]
  vpc_zone_identifier       = var.subnet_ids
  wait_for_capacity_timeout = "10m"
  metrics_granularity       = "1Minute"
  enabled_metrics = [
    "GroupTotalInstances", "GroupInServiceInstances", "GroupPendingInstances",
    "GroupTerminatingInstances", "GroupDesiredCapacity"
  ]

  mixed_instances_policy {
    instances_distribution {
      on_demand_base_capacity                  = 0
      on_demand_percentage_above_base_capacity = 0
      spot_allocation_strategy                 = "price-capacity-optimized"
    }
    launch_template {
      launch_template_specification {
        launch_template_id = aws_launch_template.worker.id
        version            = tostring(aws_launch_template.worker.latest_version)
      }
      dynamic "override" {
        for_each = var.instance_types
        content { instance_type = override.value }
      }
    }
  }
  tag {
    key                 = "spotci:managed"
    value               = "true"
    propagate_at_launch = true
  }
  tag {
    key                 = "spotci:pool"
    value               = var.pool
    propagate_at_launch = true
  }

  lifecycle {
    ignore_changes = [desired_capacity]
    precondition {
      condition     = var.max_capacity >= 1 && var.max_capacity <= 20 && floor(var.max_capacity) == var.max_capacity
      error_message = "The worker cap must be an integer between 1 and 20."
    }
    precondition {
      condition     = length(var.instance_types) > 0 && length(var.subnet_ids) >= 2
      error_message = "At least one instance type and two availability zones are required."
    }
  }
}
