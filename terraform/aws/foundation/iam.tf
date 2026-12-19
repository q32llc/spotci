resource "aws_iam_role" "worker" {
  name = "${var.pool}-worker"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_instance_profile" "worker" {
  name = "${var.pool}-worker"
  role = aws_iam_role.worker.name
}

resource "aws_iam_role" "operator" {
  name = "${var.pool}-operator"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = var.operator_trusted_principal_arn }
      Action    = "sts:AssumeRole"
    }]
  })
}
