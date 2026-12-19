output "state_table_name" {
  value = aws_dynamodb_table.pool.name
}

output "state_table_arn" {
  value = aws_dynamodb_table.pool.arn
}

output "queue_url" {
  value = aws_sqs_queue.reconcile.id
}

output "queue_arn" {
  value = aws_sqs_queue.reconcile.arn
}

output "dead_letter_queue_url" {
  value = aws_sqs_queue.dead_letter.id
}

output "github_key_secret_arn" {
  value = aws_secretsmanager_secret.github_key.arn
}

output "webhook_secret_arn" {
  value = aws_secretsmanager_secret.webhook.arn
}

output "worker_role_arn" {
  value = aws_iam_role.worker.arn
}

output "worker_role_name" {
  value = aws_iam_role.worker.name
}

output "worker_instance_profile" {
  value = aws_iam_instance_profile.worker.name
}

output "operator_role_arn" {
  value = aws_iam_role.operator.arn
}

output "operator_role_name" {
  value = aws_iam_role.operator.name
}

output "subnet_ids" {
  value = [for s in aws_subnet.public : s.id]
}

output "worker_security_group_id" {
  value = aws_security_group.worker.id
}

output "artifacts_bucket" {
  value = aws_s3_bucket.artifacts.id
}
