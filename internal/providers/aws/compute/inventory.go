package compute

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/q32llc/spotci/internal/fleet"
)

func (p *Provider) group(ctx context.Context) (types.AutoScalingGroup, error) {
	if p.client == nil || p.pool == "" || p.region == "" || p.account == "" || p.maxCapacity < 1 {
		return types.AutoScalingGroup{}, fmt.Errorf("incomplete AWS pool configuration")
	}
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.pool},
	}, p.options)
	if err != nil {
		return types.AutoScalingGroup{}, fmt.Errorf("observe AWS pool %q: %w", p.pool, err)
	}
	if out == nil || len(out.AutoScalingGroups) != 1 || aws.ToString(out.NextToken) != "" {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q inventory incomplete or missing", p.pool)
	}
	group := out.AutoScalingGroups[0]
	resource, err := arn.Parse(aws.ToString(group.AutoScalingGroupARN))
	if err != nil || resource.Service != "autoscaling" || resource.AccountID != p.account || resource.Region != p.region ||
		!strings.HasSuffix(resource.Resource, ":autoScalingGroupName/"+p.pool) || aws.ToString(group.AutoScalingGroupName) != p.pool {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool identity does not match configuration")
	}
	tags := map[string]string{}
	for _, tag := range group.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if tags["spotci:managed"] != "true" || tags["spotci:pool"] != p.pool {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q lacks matching ownership tags", p.pool)
	}
	// The ASG must guarantee Spot-only purchasing and avoid AZ rebalancing
	// after targeted scale-in. Check these settings on every inventory read.
	policy := group.MixedInstancesPolicy
	if policy == nil || policy.InstancesDistribution == nil {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q requires a verified Spot-only mixed instances policy", p.pool)
	}
	distribution := policy.InstancesDistribution
	if aws.ToInt32(distribution.OnDemandBaseCapacity) != 0 || distribution.OnDemandPercentageAboveBaseCapacity == nil ||
		*distribution.OnDemandPercentageAboveBaseCapacity != 0 || len(distribution.DistributionSegments) > 0 {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q allows unapproved on-demand capacity", p.pool)
	}
	suspended := false
	for _, process := range group.SuspendedProcesses {
		if aws.ToString(process.ProcessName) == "AZRebalance" {
			suspended = true
		}
	}
	if !suspended || aws.ToBool(group.CapacityRebalance) {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q must disable automatic rebalancing", p.pool)
	}
	if unit := aws.ToString(group.DesiredCapacityType); unit != "" && unit != "units" {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q requires instance-count capacity", p.pool)
	}
	if group.DesiredCapacity == nil || group.MinSize == nil || group.MaxSize == nil || *group.MinSize != 0 ||
		*group.DesiredCapacity < 0 || int(*group.DesiredCapacity) > p.maxCapacity || int(*group.MaxSize) > p.maxCapacity || *group.DesiredCapacity > *group.MaxSize {
		return types.AutoScalingGroup{}, fmt.Errorf("AWS pool %q capacity outside configured bounds", p.pool)
	}
	return group, nil
}

func (p *Provider) Observe(ctx context.Context) (fleet.Observation, error) {
	group, err := p.group(ctx)
	if err != nil {
		return fleet.Observation{}, err
	}
	observation := fleet.Observation{Target: int(*group.DesiredCapacity)}
	seen := map[string]bool{}
	for _, instance := range group.Instances {
		id := aws.ToString(instance.InstanceId)
		if id == "" || seen[id] || aws.ToString(instance.WeightedCapacity) != "" && aws.ToString(instance.WeightedCapacity) != "1" {
			return fleet.Observation{}, fmt.Errorf("AWS pool %q returned invalid instance inventory", p.pool)
		}
		seen[id] = true
		action := lifecycleAction(instance.LifecycleState, aws.ToString(instance.HealthStatus))
		observation.Instances = append(observation.Instances, fleet.Instance{
			ID: id, Name: id, Generation: 1, Action: action, Location: p.region,
			URL: fmt.Sprintf("https://%s.console.aws.amazon.com/ec2/home?region=%s#InstanceDetails:instanceId=%s", p.region, p.region, id),
		})
	}
	// Only the freshest launch activity can classify unallocated capacity. A
	// pending or successful launch remains reserved until the next inventory read.
	if observation.Target > len(observation.Instances) {
		exhausted, err := p.capacityExhausted(ctx, group)
		if err != nil {
			return fleet.Observation{}, err
		}
		if exhausted {
			for i := len(observation.Instances); i < observation.Target; i++ {
				observation.Instances = append(observation.Instances, fleet.Instance{
					Action: fleet.ActionPending, Location: p.region, CapacityExhausted: true,
				})
			}
		}
	}
	return observation, nil
}

func lifecycleAction(state types.LifecycleState, health string) string {
	if state == types.LifecycleStateInService && health == "Healthy" {
		return fleet.ActionSettled
	}
	if strings.HasPrefix(string(state), "Terminating") || state == types.LifecycleStateTerminated || state == types.LifecycleStateDetaching || state == types.LifecycleStateDetached || health == "Unhealthy" {
		return fleet.ActionRetiring
	}
	return fleet.ActionPending
}
