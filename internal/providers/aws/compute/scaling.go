package compute

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/q32llc/spotci/internal/fleet"
)

func (p *Provider) Resize(ctx context.Context, target int) error {
	if target < 0 || target > p.maxCapacity {
		return fmt.Errorf("AWS capacity outside configured bounds: %d", target)
	}
	group, err := p.group(ctx)
	if err != nil {
		return err
	}
	if target > int(*group.MaxSize) {
		return fmt.Errorf("AWS pool maximum is %d", *group.MaxSize)
	}
	current := int(*group.DesiredCapacity)
	if target == current {
		return nil
	}
	// Decrease desired capacity only if all members have retired. The explicit
	// Delete path below targets a particular worker and decrements its slot.
	if target < current && len(group.Instances) > target {
		return fmt.Errorf("AWS pool still has workers; retire identified workers first")
	}
	if target > current && len(group.Instances) > current {
		return fmt.Errorf("AWS pool retirement still in progress")
	}
	_, err = p.client.SetDesiredCapacity(ctx, &autoscaling.SetDesiredCapacityInput{
		AutoScalingGroupName: aws.String(p.pool),
		DesiredCapacity:      aws.Int32(int32(target)),
		HonorCooldown:        aws.Bool(false),
	}, p.options)
	return err
}

func (p *Provider) Delete(ctx context.Context, instance fleet.Instance) error {
	if instance.ID == "" || instance.ID != instance.Name || instance.EffectiveGeneration() != 1 {
		return fmt.Errorf("invalid AWS worker identity")
	}
	group, err := p.group(ctx)
	if err != nil {
		return err
	}
	for _, member := range group.Instances {
		if aws.ToString(member.InstanceId) != instance.ID {
			continue
		}
		if lifecycleAction(member.LifecycleState, aws.ToString(member.HealthStatus)) == fleet.ActionRetiring {
			return nil
		}
		if member.LifecycleState != types.LifecycleStateInService || *group.DesiredCapacity <= 0 {
			return fmt.Errorf("AWS worker is not in a retireable state")
		}
		// No automatic SDK retry: the desired-capacity decrement is a side effect.
		// A subsequent reconciliation reads membership before considering a retry.
		_, err = p.client.TerminateInstanceInAutoScalingGroup(ctx, &autoscaling.TerminateInstanceInAutoScalingGroupInput{
			AutoScalingGroupName:           aws.String(p.pool),
			InstanceIds:                    []string{instance.ID},
			ShouldDecrementDesiredCapacity: aws.Bool(true),
		}, p.options, func(o *autoscaling.Options) { o.Retryer = aws.NopRetryer{} })
		return err
	}
	return nil // An already-removed member needs no capacity decrement.
}
