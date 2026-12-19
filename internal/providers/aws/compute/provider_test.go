package compute

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/providertest"
)

type fakeAPI struct {
	group                    types.AutoScalingGroup
	activities               []types.Activity
	setCalls, terminateCalls int
	terminateError           error
	describeError            error
	region                   string
}

func (f *fakeAPI) DescribeAutoScalingGroups(_ context.Context, _ *autoscaling.DescribeAutoScalingGroupsInput, opts ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	if f.describeError != nil {
		return nil, f.describeError
	}
	var o autoscaling.Options
	for _, opt := range opts {
		opt(&o)
	}
	f.region = o.Region
	return &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []types.AutoScalingGroup{f.group}}, nil
}
func (f *fakeAPI) DescribeScalingActivities(context.Context, *autoscaling.DescribeScalingActivitiesInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeScalingActivitiesOutput, error) {
	return &autoscaling.DescribeScalingActivitiesOutput{Activities: f.activities}, nil
}
func (f *fakeAPI) SetDesiredCapacity(_ context.Context, in *autoscaling.SetDesiredCapacityInput, _ ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error) {
	f.setCalls++
	f.group.DesiredCapacity = in.DesiredCapacity
	return &autoscaling.SetDesiredCapacityOutput{}, nil
}
func (f *fakeAPI) TerminateInstanceInAutoScalingGroup(_ context.Context, in *autoscaling.TerminateInstanceInAutoScalingGroupInput, opts ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	f.terminateCalls++
	if aws.ToString(in.AutoScalingGroupName) != "spotci-pool" || len(in.InstanceIds) != 1 || !aws.ToBool(in.ShouldDecrementDesiredCapacity) {
		return nil, errors.New("incorrect scoped termination request")
	}
	var o autoscaling.Options
	for _, opt := range opts {
		opt(&o)
	}
	if o.Retryer == nil || o.Retryer.MaxAttempts() != 1 {
		return nil, errors.New("side effect must not be automatically retried")
	}
	for i, instance := range f.group.Instances {
		if aws.ToString(instance.InstanceId) == in.InstanceIds[0] {
			f.group.Instances[i].LifecycleState = types.LifecycleStateTerminating
			*f.group.DesiredCapacity--
			return &autoscaling.TerminateInstanceInAutoScalingGroupOutput{}, f.terminateError
		}
	}
	return nil, errors.New("instance not in group")
}
func fixture() (*fakeAPI, *Provider) {
	created := time.Now().Add(-time.Hour)
	f := &fakeAPI{group: types.AutoScalingGroup{
		AutoScalingGroupName: aws.String("spotci-pool"),
		AutoScalingGroupARN:  aws.String("arn:aws:autoscaling:us-east-1:123456789012:autoScalingGroup:group-id:autoScalingGroupName/spotci-pool"),
		CreatedTime:          &created,
		MinSize:              aws.Int32(0), MaxSize: aws.Int32(2), DesiredCapacity: aws.Int32(0),
		Tags:                 []types.TagDescription{{Key: aws.String("spotci:managed"), Value: aws.String("true")}, {Key: aws.String("spotci:pool"), Value: aws.String("spotci-pool")}},
		MixedInstancesPolicy: &types.MixedInstancesPolicy{InstancesDistribution: &types.InstancesDistribution{OnDemandBaseCapacity: aws.Int32(0), OnDemandPercentageAboveBaseCapacity: aws.Int32(0)}},
		SuspendedProcesses:   []types.SuspendedProcess{{ProcessName: aws.String("AZRebalance")}},
	}}
	return f, New(f, "123456789012", "us-east-1", "spotci-pool", 2)
}
func healthy(id string) types.Instance {
	return types.Instance{InstanceId: aws.String(id), LifecycleState: types.LifecycleStateInService, HealthStatus: aws.String("Healthy")}
}
func TestScaleRetireAndObserve(t *testing.T) {
	ctx := context.Background()
	f, p := fixture()
	if err := p.Resize(ctx, 3); err == nil {
		t.Fatal("hard cap bypass")
	}
	if err := p.Resize(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := p.Resize(ctx, 2); err != nil || f.setCalls != 1 {
		t.Fatalf("resize replay: calls=%d err=%v", f.setCalls, err)
	}
	f.group.Instances = []types.Instance{healthy("i-a"), healthy("i-b")}
	ob, err := p.Observe(ctx)
	if err != nil || ob.Target != 2 || ob.Instances[0].ID != "i-a" || ob.Instances[0].Name != "i-a" || !ob.Instances[0].Settled() || ob.Instances[0].Generation != 1 || f.region != "us-east-1" {
		t.Fatalf("observation %+v err=%v", ob, err)
	}
	if err := p.Resize(ctx, 0); err == nil {
		t.Fatal("arbitrary scale-in accepted")
	}
	f.terminateError = errors.New("response lost")
	if err := p.Delete(ctx, ob.Instances[0]); err == nil {
		t.Fatal("lost response ignored")
	}
	if err := p.Delete(ctx, ob.Instances[0]); err != nil || f.terminateCalls != 1 || *f.group.DesiredCapacity != 1 {
		t.Fatalf("termination replay: calls=%d err=%v", f.terminateCalls, err)
	}
	if err := p.Resize(ctx, 2); err == nil {
		t.Fatal("replacement while retirement outstanding")
	}
	f.group.Instances = f.group.Instances[1:]
	f.terminateError = nil
	if err := p.Delete(ctx, ob.Instances[1]); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, ob.Instances[0]); err != nil || f.terminateCalls != 2 {
		t.Fatalf("retired id replay: calls=%d err=%v", f.terminateCalls, err)
	}
	f.group.Instances = nil
	ob, err = p.Observe(ctx)
	if err != nil || ob.Target != 0 || len(ob.Instances) != 0 {
		t.Fatalf("not at zero: %+v %v", ob, err)
	}
}
func TestCapacityFailureClassification(t *testing.T) {
	f, p := fixture()
	*f.group.DesiredCapacity = 1
	now := time.Now()
	started := now.Add(-time.Second)
	activity := types.Activity{
		AutoScalingGroupName: aws.String("spotci-pool"),
		StartTime:            &started, EndTime: &now, StatusCode: types.ScalingActivityStatusCodeFailed,
		Description:   aws.String("Launching a new EC2 instance. Status Reason: insufficient capacity."),
		StatusMessage: aws.String("InsufficientInstanceCapacity"),
	}
	f.activities = []types.Activity{activity}
	ob, err := p.Observe(context.Background())
	if err != nil || len(ob.Instances) != 1 || !ob.Instances[0].CapacityExhausted || ob.Instances[0].ID != "" || ob.Instances[0].Action != fleet.ActionPending {
		t.Fatalf("capacity exhaustion: %+v %v", ob, err)
	}
	f.activities[0].StatusMessage = aws.String("Quota exceeded")
	ob, err = p.Observe(context.Background())
	if err != nil || len(ob.Instances) != 0 || ob.Target != 1 {
		t.Fatalf("quota classified as exhaustion: %+v %v", ob, err)
	}
	f.activities[0] = activity
	f.group.Instances = []types.Instance{{InstanceId: aws.String("i-pending"), LifecycleState: types.LifecycleStatePending, HealthStatus: aws.String("Healthy")}}
	ob, err = p.Observe(context.Background())
	if err != nil || len(ob.Instances) != 1 || ob.Instances[0].CapacityExhausted || ob.Instances[0].Settled() {
		t.Fatalf("pending worker treated as failed: %+v %v", ob, err)
	}
}
func TestRejectForeignAndUnknownInventory(t *testing.T) {
	ctx := context.Background()
	f, p := fixture()
	f.group.AutoScalingGroupARN = aws.String("arn:aws:autoscaling:us-east-1:999999999999:autoScalingGroup:group-id:autoScalingGroupName/spotci-pool")
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("foreign account accepted")
	}
	f, p = fixture()
	f.describeError = errors.New("inventory unavailable")
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("unknown inventory accepted")
	}
	if err := p.Resize(ctx, 1); err == nil || f.setCalls != 0 {
		t.Fatal("scaled with unknown inventory")
	}
	f, p = fixture()
	f.group.Tags = nil
	if err := p.Resize(ctx, 1); err == nil {
		t.Fatal("unowned group modified")
	}
}

func TestSharedPoolContract(t *testing.T) {
	f, p := fixture()
	next := 0
	advance := func() {
		live := f.group.Instances[:0]
		for _, member := range f.group.Instances {
			if member.LifecycleState != types.LifecycleStateTerminating {
				live = append(live, member)
			}
		}
		for len(live) < int(*f.group.DesiredCapacity) {
			next++
			live = append(live, healthy(fmt.Sprintf("i-%d", next)))
		}
		f.group.Instances = live
	}
	providertest.RunPoolContract(t, providertest.PoolFixture{Provider: p, Advance: advance, Allocations: func() int { return len(f.group.Instances) }})
}

func TestRejectOnDemandAndRebalancingDrift(t *testing.T) {
	ctx := context.Background()
	f, p := fixture()
	*f.group.MixedInstancesPolicy.InstancesDistribution.OnDemandPercentageAboveBaseCapacity = 100
	if err := p.Resize(ctx, 1); err == nil || f.setCalls != 0 {
		t.Fatal("unapproved on-demand capacity accepted")
	}
	f, p = fixture()
	f.group.SuspendedProcesses = nil
	if err := p.Resize(ctx, 1); err == nil || f.setCalls != 0 {
		t.Fatal("unsafe rebalancing accepted")
	}
}
