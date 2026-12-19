output "pool_name" {
  value = aws_autoscaling_group.worker.name
}
output "launch_template_version" {
  value = aws_launch_template.worker.latest_version
}
