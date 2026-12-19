package compute

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

func (p *Provider) capacityExhausted(ctx context.Context, group types.AutoScalingGroup) (bool, error) {
	activity, err := p.client.DescribeScalingActivities(ctx, &autoscaling.DescribeScalingActivitiesInput{
		AutoScalingGroupName: aws.String(p.pool),
		MaxRecords:           aws.Int32(10),
	}, p.options)
	if err != nil {
		return false, fmt.Errorf("observe AWS launch activity: %w", err)
	}
	if activity == nil {
		return false, fmt.Errorf("AWS launch activity response missing")
	}
	// AWS returns the most recent activities first. An unrelated activity or an
	// ambiguous timeline provides no proof that the missing workers cannot launch.
	if len(activity.Activities) == 0 {
		return false, nil
	}
	latest := activity.Activities[0]
	if aws.ToString(latest.AutoScalingGroupName) != p.pool || latest.EndTime == nil || latest.StartTime == nil || group.CreatedTime == nil ||
		latest.EndTime.Before(*latest.StartTime) || latest.EndTime.After(time.Now()) ||
		latest.StartTime.Before(*group.CreatedTime) || time.Since(*latest.EndTime) > 2*time.Minute ||
		latest.StatusCode != types.ScalingActivityStatusCodeFailed ||
		!strings.Contains(strings.ToLower(aws.ToString(latest.Description)), "launching") {
		return false, nil
	}
	message := strings.ToLower(aws.ToString(latest.StatusMessage))
	return strings.Contains(message, "insufficientinstancecapacity") ||
		strings.Contains(message, "insufficient capacity") ||
		strings.Contains(message, "unfulfillablecapacity") ||
		strings.Contains(message, "there is no spot capacity available"), nil
}
