package compute

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/q32llc/spotci/internal/fleet"
)

// API is the Auto Scaling surface used by a disposable worker pool.
type API interface {
	DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error)
	DescribeScalingActivities(context.Context, *autoscaling.DescribeScalingActivitiesInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeScalingActivitiesOutput, error)
	SetDesiredCapacity(context.Context, *autoscaling.SetDesiredCapacityInput, ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error)
	TerminateInstanceInAutoScalingGroup(context.Context, *autoscaling.TerminateInstanceInAutoScalingGroupInput, ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error)
}

type Provider struct {
	client                API
	account, region, pool string
	maxCapacity           int
}

func New(client API, account, region, pool string, maxCapacity int) *Provider {
	return &Provider{client: client, account: account, region: region, pool: pool, maxCapacity: maxCapacity}
}

func (p *Provider) ForPool(location, pool string) (fleet.Provider, error) {
	if location == "" || pool == "" {
		return nil, fmt.Errorf("AWS pool name and region are required")
	}
	return New(p.client, p.account, location, pool, p.maxCapacity), nil
}

func (p *Provider) options(o *autoscaling.Options) { o.Region = p.region }

var _ fleet.Provider = (*Provider)(nil)
