package cost

// AWSTemplate lists the charges a customer should measure or estimate. Public
// references identify where to obtain prices; no account-specific price or
// usage is assumed. Set a sourced zero quantity for an unused service.
func AWSTemplate(region string) Input {
	input := Input{Provider: "aws", Region: region, MonthlyHours: 730, Rates: map[string]Rate{}}
	rate := func(id, unit, url string) { input.Rates[id] = Rate{Unit: unit, Reference: url} }
	item := func(id, label, basis, rate string) {
		input.Items = append(input.Items, Item{ID: id, Label: label, Basis: basis, Rate: rate, Usage: Usage{Evidence: Estimate}})
	}
	spot := "https://aws.amazon.com/ec2/spot/pricing/"
	ebs := "https://aws.amazon.com/ebs/pricing/"
	vpc := "https://aws.amazon.com/vpc/pricing/"
	ec2 := "https://aws.amazon.com/ec2/pricing/on-demand/"
	logs := "https://aws.amazon.com/cloudwatch/pricing/"
	sqs := "https://aws.amazon.com/sqs/pricing/"
	dynamo := "https://aws.amazon.com/dynamodb/pricing/on-demand/"
	secrets := "https://aws.amazon.com/secrets-manager/pricing/"
	lambda := "https://aws.amazon.com/lambda/pricing/"
	api := "https://aws.amazon.com/api-gateway/pricing/"
	s3 := "https://aws.amazon.com/s3/pricing/"
	rate("spot", "worker-hour", spot)
	item("successful_compute", "Successful job execution", PerSuccess, "spot")
	item("boot_and_retire", "Worker boot and retirement across all attempts", PerSuccess, "spot")
	item("failed_and_interrupted_compute", "Execution time of failed and interrupted attempts", PerSuccess, "spot")
	item("idle_compute", "Idle or speculative workers", Monthly, "spot")
	rate("ebs_volume", "GB-month", ebs)
	item("worker_ebs", "Worker EBS capacity prorated over allocated time", PerSuccess, "ebs_volume")
	item("retained_ebs", "Retained or idle EBS capacity", Monthly, "ebs_volume")
	rate("ebs_iops", "IOPS-month", ebs)
	item("additional_ebs_iops", "Additional provisioned EBS IOPS beyond included capacity", PerSuccess, "ebs_iops")
	rate("ebs_throughput", "MB/s-month", ebs)
	item("additional_ebs_throughput", "Additional provisioned EBS throughput", PerSuccess, "ebs_throughput")
	rate("snapshot", "GB-month", ebs)
	item("ami_snapshots", "AMI snapshots and retained backups", Monthly, "snapshot")
	rate("registry_storage", "GB-month", "https://aws.amazon.com/ecr/pricing/")
	item("registry_storage", "Container image registry storage", Monthly, "registry_storage")
	rate("ipv4", "address-hour", vpc)
	item("worker_ipv4", "Worker public IPv4 allocation time", PerSuccess, "ipv4")
	item("idle_ipv4", "Other public IPv4 including NAT and idle allocations", Monthly, "ipv4")
	rate("nat_hour", "gateway-hour", vpc)
	item("nat_gateway", "NAT gateway running hours", Monthly, "nat_hour")
	rate("nat_data", "GB", vpc)
	item("nat_data", "NAT gateway data processing", PerSuccess, "nat_data")
	rate("egress", "GB", ec2)
	item("egress", "Network egress and charged cross-zone traffic", PerSuccess, "egress")
	rate("log_ingest", "GB", logs)
	item("job_log_ingest", "Job-related CloudWatch log ingestion", PerSuccess, "log_ingest")
	item("idle_log_ingest", "Periodic controller and idle log ingestion", Monthly, "log_ingest")
	rate("log_storage", "GB-month", logs)
	item("log_storage", "Retained CloudWatch logs", Monthly, "log_storage")
	rate("log_queries", "GB scanned", logs)
	item("log_queries", "CloudWatch log queries", Monthly, "log_queries")
	rate("sqs_request", "billable request", sqs)
	item("job_sqs", "Workload-related queue requests including retries", PerSuccess, "sqs_request")
	item("idle_sqs", "Periodic and idle queue requests", Monthly, "sqs_request")
	rate("dynamo_write", "write request unit", dynamo)
	rate("dynamo_read", "read request unit", dynamo)
	rate("dynamo_storage", "GB-month", dynamo)
	item("job_dynamo_write", "Workload DynamoDB writes", PerSuccess, "dynamo_write")
	item("job_dynamo_read", "Workload DynamoDB reads", PerSuccess, "dynamo_read")
	item("idle_dynamo_write", "Periodic and idle DynamoDB writes", Monthly, "dynamo_write")
	item("idle_dynamo_read", "Periodic and idle DynamoDB reads", Monthly, "dynamo_read")
	item("dynamo_storage", "DynamoDB storage and retained backup capacity", Monthly, "dynamo_storage")
	rate("secret_storage", "secret-month", secrets)
	rate("secret_access", "API request", secrets)
	item("secret_storage", "Secrets Manager retained secrets", Monthly, "secret_storage")
	item("job_secret_access", "Workload Secrets Manager API calls", PerSuccess, "secret_access")
	item("idle_secret_access", "Periodic and idle Secrets Manager API calls", Monthly, "secret_access")
	rate("lambda_compute", "GB-second", lambda)
	rate("lambda_invocation", "invocation", lambda)
	item("job_lambda_compute", "Workload Lambda memory-duration", PerSuccess, "lambda_compute")
	item("job_lambda_invocations", "Workload Lambda invocations", PerSuccess, "lambda_invocation")
	item("idle_lambda_compute", "Periodic and idle Lambda memory-duration", Monthly, "lambda_compute")
	item("idle_lambda_invocations", "Periodic and idle Lambda invocations", Monthly, "lambda_invocation")
	rate("api_request", "billable request", api)
	item("job_api_requests", "Workload API Gateway requests", PerSuccess, "api_request")
	item("idle_api_requests", "Periodic and operator API Gateway requests", Monthly, "api_request")
	rate("s3_storage", "GB-month", s3)
	rate("s3_requests", "request", s3)
	item("artifact_storage", "Retained artifact and release-object storage", Monthly, "s3_storage")
	item("artifact_requests", "Artifact object requests", PerSuccess, "s3_requests")
	rate("cognito", "monthly active user", "https://aws.amazon.com/cognito/pricing/")
	item("cognito", "Operator identities", Monthly, "cognito")
	rate("operator_time", "hour", "")
	item("operator_time", "Team management and incident-response time", Monthly, "operator_time")
	rate("support", "monthly charge", "")
	item("support", "Support and service subscription", Monthly, "support")
	rate("setup", "monthly amortized charge", "")
	item("setup", "Initial setup amortization", Monthly, "setup")
	rate("other", "USD charge", "")
	item("other_monthly", "Other recurring charges including scheduled events and taxes", Monthly, "other")
	item("other_usage", "Other usage-dependent charges including scheduled events and taxes", PerSuccess, "other")
	input.Baseline = Baseline{
		MonthlyBill:   &Rate{Unit: "month"},
		FixedMonthly:  &Rate{Unit: "month"},
		PerSuccess:    &Rate{Unit: "success"},
		MonthlyCredit: &Rate{Unit: "month"},
	}
	return input
}
