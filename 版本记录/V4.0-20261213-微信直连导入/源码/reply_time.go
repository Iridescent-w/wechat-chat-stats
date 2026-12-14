package main

import "sort"

type replyObservation struct {
	gap    int64
	sender int
}

type replyCurvePoint struct {
	LimitMinutes int64       `json:"limit_minutes"`
	Average      interface{} `json:"average_seconds"`
	SelfAverage  interface{} `json:"self_average_seconds"`
	OtherAverage interface{} `json:"other_average_seconds"`
	Samples      int64       `json:"samples"`
	SelfSamples  int64       `json:"self_samples"`
	OtherSamples int64       `json:"other_samples"`
}

type replyBin struct {
	Label        string `json:"label"`
	Samples      int64  `json:"samples"`
	SelfSamples  int64  `json:"self_samples"`
	OtherSamples int64  `json:"other_samples"`
}

// A reply is a change of direction within the configured gap.
type replyTiming struct {
	gapSeconds             int64
	previousTS             int64
	previousSender         int
	hasPrevious            bool
	minuteOnly             int64
	total, count           int64
	selfTotal, selfCount   int64
	otherTotal, otherCount int64
	observations           []replyObservation
}

func (r *replyTiming) addTimed(sender int, ts int64, typ string, minuteOnly bool) {
	if minuteOnly {
		r.minuteOnly++
		r.hasPrevious = false
		return
	}
	r.add(sender, ts, typ)
}

func (r *replyTiming) add(sender int, ts int64, typ string) {
	if ts <= 0 || (sender != 0 && sender != 1) || typ == "系统" || typ == "系统消息" || typ == "撤回" {
		return
	}
	gap := ts - r.previousTS
	if r.hasPrevious && sender != r.previousSender && gap >= 0 {
		r.observations = append(r.observations, replyObservation{gap, sender})
		if gap < r.limit() {
			r.total += gap
			r.count++
			if sender == 1 {
				r.selfTotal += gap
				r.selfCount++
			} else {
				r.otherTotal += gap
				r.otherCount++
			}
		}
	}
	r.previousTS, r.previousSender, r.hasPrevious = ts, sender, true
}

func (r *replyTiming) limit() int64 {
	if r.gapSeconds <= 0 {
		return 1800
	}
	return r.gapSeconds
}

func replyAverage(total, count int64) interface{} {
	if count == 0 {
		return nil
	}
	return float64(total) / float64(count)
}

func (r *replyTiming) report() map[string]interface{} {
	curve, distribution := r.analysis()
	return map[string]interface{}{
		"minute_only_messages": r.minuteOnly,
		"average_seconds":      replyAverage(r.total, r.count), "samples": r.count,
		"self_average_seconds": replyAverage(r.selfTotal, r.selfCount), "self_samples": r.selfCount,
		"other_average_seconds": replyAverage(r.otherTotal, r.otherCount), "other_samples": r.otherCount,
		"median_seconds": r.quantile(0, .5), "p90_seconds": r.quantile(0, .9),
		"self_median_seconds": r.quantile(1, .5), "self_p90_seconds": r.quantile(1, .9),
		"other_median_seconds": r.quantile(2, .5), "other_p90_seconds": r.quantile(2, .9),
		"session_gap_seconds": r.limit(),
		"curve":               curve, "distribution": distribution,
	}
}

func (r *replyTiming) quantile(sender int, q float64) interface{} {
	values := make([]int64, 0, len(r.observations))
	for _, item := range r.observations {
		if item.gap >= r.limit() {
			continue
		}
		if (sender == 1 && item.sender != 1) || (sender == 2 && item.sender == 1) {
			continue
		}
		values = append(values, item.gap)
	}
	if len(values) == 0 {
		return nil
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	position := float64(len(values)-1) * q
	index := int(position)
	if index+1 == len(values) {
		return float64(values[index])
	}
	return float64(values[index]) + (position-float64(index))*float64(values[index+1]-values[index])
}

func (r *replyTiming) analysis() ([]replyCurvePoint, []replyBin) {
	limits := []int64{1, 2, 3, 5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 360, 720, 1440, 2880, 4320, 10080}
	limits = append(limits, r.limit()/60)
	sort.Slice(limits, func(i, j int) bool { return limits[i] < limits[j] })
	sort.Slice(r.observations, func(i, j int) bool { return r.observations[i].gap < r.observations[j].gap })
	curve := make([]replyCurvePoint, 0, len(limits))
	var selfSum, selfCount, otherSum, otherCount int64
	index := 0
	for _, limit := range limits {
		if len(curve) > 0 && curve[len(curve)-1].LimitMinutes == limit {
			continue
		}
		for index < len(r.observations) && r.observations[index].gap < limit*60 {
			item := r.observations[index]
			if item.sender == 1 {
				selfSum += item.gap
				selfCount++
			} else {
				otherSum += item.gap
				otherCount++
			}
			index++
		}
		curve = append(curve, replyCurvePoint{
			LimitMinutes: limit,
			Average:      replyAverage(selfSum+otherSum, selfCount+otherCount),
			SelfAverage:  replyAverage(selfSum, selfCount), OtherAverage: replyAverage(otherSum, otherCount),
			Samples: selfCount + otherCount, SelfSamples: selfCount, OtherSamples: otherCount,
		})
	}
	// Half-open bins include all direction changes, independent of the selected cutoff.
	bounds := []int64{60, 300, 600, 1800, 3600, 7200, 21600, 86400, 604800}
	labels := []string{"不足1分钟", "1–5分钟", "5–10分钟", "10–30分钟", "30–60分钟", "1–2小时", "2–6小时", "6–24小时", "1–7天", "7天及以上"}
	bins := make([]replyBin, len(labels))
	for i, label := range labels {
		bins[i].Label = label
	}
	for _, item := range r.observations {
		i := sort.Search(len(bounds), func(i int) bool { return item.gap < bounds[i] })
		bins[i].Samples++
		if item.sender == 1 {
			bins[i].SelfSamples++
		} else {
			bins[i].OtherSamples++
		}
	}
	return curve, bins
}
