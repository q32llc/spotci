package sizing

import (
	"sort"
	"time"
)

func median(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	return values[len(values)/2]
}

func summarize(observations []Observation) Evidence {
	result := Evidence{Samples: len(observations), Confidence: "low"}
	var durations, queues, costs []int64
	for _, observation := range observations {
		if observation.Outcome == MemoryFailure {
			result.MemoryFailures++
		}
		if !observation.Complete || observation.Outcome != Success {
			continue
		}
		result.CompleteSamples++
		if observation.PeakMemoryMiB > result.PeakMemoryMiB {
			result.PeakMemoryMiB = observation.PeakMemoryMiB
		}
		cores := float64(observation.CPUCoreMillis) / float64(observation.Duration.Milliseconds())
		if cores > result.AverageCPUCores {
			result.AverageCPUCores = cores
		}
		durations = append(durations, int64(observation.Duration))
		queues = append(queues, int64(observation.Queue))
		costs = append(costs, observation.CostMicros)
	}
	result.MedianDuration = time.Duration(median(durations))
	result.MedianQueue = time.Duration(median(queues))
	result.MedianCostMicros = median(costs)
	if stable(observations) {
		result.Confidence = "high"
	}
	return result
}

func stable(observations []Observation) bool {
	if len(observations) < minimumSamples {
		return false
	}
	shortest, longest := observations[0].Duration, observations[0].Duration
	concurrency := observations[0].Concurrency
	for _, observation := range observations {
		if !observation.Complete || observation.Outcome != Success || observation.Concurrency != concurrency {
			return false
		}
		if observation.Duration < shortest {
			shortest = observation.Duration
		}
		if observation.Duration > longest {
			longest = observation.Duration
		}
	}
	return float64(longest) <= float64(shortest)*1.25
}
