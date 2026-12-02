package enhanced

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promlog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/percona/rds_exporter/sessions"
)

const renamedInstance = blueGreenPrimaryInstance + "-old1"

// payloadInstancePattern matches the payload_instance value of a logfmt line, quoted or bare.
var payloadInstancePattern = regexp.MustCompile(`payload_instance=("(?:[^"\\]|\\.)*"|\S*)`)

// loggedPayloadInstances returns every payload_instance value logged into buf, unquoted.
func loggedPayloadInstances(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()

	matches := payloadInstancePattern.FindAllStringSubmatch(buf.String(), -1)
	values := make([]string, 0, len(matches))

	for _, match := range matches {
		value := match[1]
		if strings.HasPrefix(value, `"`) {
			unquoted, err := strconv.Unquote(value)
			require.NoError(t, err, "logfmt quotes a value the way Go does")

			value = unquoted
		}

		values = append(values, value)
	}

	return values
}

func TestForeignEvents(t *testing.T) {
	t.Parallel()

	t.Run("stores nothing for an event naming a renamed box", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		metrics := scraper.scrape(t.Context())

		assert.Empty(t, metrics, "the box AWS renamed is not the instance PMM was configured with")
		assert.Equal(t, uint64(1), scraper.counts.foreign)
	})

	t.Run("keeps the sample of the instance when a newer event names another", func(t *testing.T) {
		t.Parallel()

		own := testEventTime().Add(-time.Minute)
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {
				osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, own),
				osMetricsEventFor(oldResourceID, renamedInstance, testEventTime()),
			},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		metrics := scraper.scrape(t.Context())

		require.Contains(t, metrics, testKey(blueGreenPrimaryInstance))
		assert.Equal(t, own, metrics[testKey(blueGreenPrimaryInstance)].eventTime,
			"a foreign event may not supersede the instance's own")
		assert.Equal(t, uint64(1), scraper.counts.foreign)
	})

	t.Run("drops an event whose document names no instance", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, "", testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		assert.Empty(t, scraper.scrape(t.Context()))
		assert.Equal(t, uint64(1), scraper.counts.foreign)
	})

	t.Run("compares the names byte for byte", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, strings.ToUpper(blueGreenPrimaryInstance), testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		assert.Empty(t, scraper.scrape(t.Context()),
			"the configured name is the exact key DescribeDBInstances is read by, so the event must match it exactly")
	})

	t.Run("checks every instance sharing the stream on its own", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			sameResourceID: {osMetricsEventFor(sameResourceID, unchangedPrimaryInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, sameResourceID),
			testInstance(unchangedPrimaryInstance, sameResourceID),
		})

		metrics := scraper.scrape(t.Context())

		assert.NotContains(t, metrics, testKey(blueGreenPrimaryInstance))
		assert.Contains(t, metrics, testKey(unchangedPrimaryInstance))
		assert.Equal(t, uint64(1), scraper.counts.foreign)
	})

	t.Run("counts the request as answered", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		scraper.scrape(t.Context())

		assert.True(t, scraper.evidence.answered)
		assert.Zero(t, scraper.missing.len(), "a stream that answered is not missing, whoever its events name")
		assert.False(t, scraper.group.blamed)
		assert.Empty(t, scraper.counts.errors, "a foreign event is not a collection error")
	})

	t.Run("does not move the request window", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})
		start := scraper.nextStartTime

		scraper.scrape(t.Context())

		assert.Equal(t, start, scraper.nextStartTime,
			"the instance's own events from before the foreign one must still be requested")
	})

	t.Run("does not extend the stored sample", func(t *testing.T) {
		t.Parallel()

		eventTime := testEventTime()
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, eventTime.Add(-time.Minute))},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})
		collector := configuredCollector(map[instanceKey]storedSample{}, blueGreenPrimaryInstance)

		now := time.Now()
		collector.setMetrics(scraper.result(scraper.scrape(t.Context())), now)
		expiresAt := collector.metrics[testKey(blueGreenPrimaryInstance)].expiresAt

		client.events[oldResourceID] = []types.FilteredLogEvent{osMetricsEventFor(oldResourceID, renamedInstance, eventTime)}
		foreignOnly := scraper.result(scraper.scrape(t.Context()))
		collector.setMetrics(foreignOnly, now.Add(time.Minute))

		assert.Equal(t, expiresAt, collector.metrics[testKey(blueGreenPrimaryInstance)].expiresAt)

		up := findMetric(collectSamplesAt(t, collector, expiresAt), upMetricName, blueGreenPrimaryInstance)
		require.NotNil(t, up)
		assert.InDelta(t, 0.0, up.Value, 0, "with only foreign events the sample expires on schedule")
	})

	t.Run("never exports the name the document carries", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
			sameResourceID: {
				osMetricsEventFor(sameResourceID, unchangedPrimaryInstance, testEventTime()),
			},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
			testInstance(unchangedPrimaryInstance, sameResourceID),
		})
		collector := configuredCollector(map[instanceKey]storedSample{}, blueGreenPrimaryInstance, unchangedPrimaryInstance)

		collector.setMetrics(scraper.result(scraper.scrape(t.Context())), time.Now())

		metrics := collect(t, collector)
		require.NotEmpty(t, metrics)

		for _, metric := range metrics {
			for name, value := range metric.Labels {
				assert.NotEqual(t, renamedInstance, value, "%s{%s}", metric.Name, name)
			}
		}

		foreign := findMetricByName(metrics, foreignEventsMetricName)
		require.NotNil(t, foreign)
		assert.InDelta(t, 1.0, foreign.Value, 0)
		assert.Equal(t, prometheus.Labels{regionLabel: testRegion}, foreign.Labels)
	})

	t.Run("hands the count to the collector once", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		first := scraper.result(scraper.scrape(t.Context()))
		second := scraper.result(map[instanceKey]instanceMetrics{})

		assert.Equal(t, uint64(1), first.counts.foreign)
		assert.Zero(t, second.counts.foreign)
	})

	t.Run("counts an event read again once", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		scraper := scraperLoggingTo(&buf, renamedBoxClient(), []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, oldResourceID),
		})

		first := scraper.result(scraper.scrape(t.Context()))
		again := scraper.result(scraper.scrape(t.Context()))

		require.Equal(t, uint64(1), first.counts.foreign)
		assert.Zero(t, again.counts.foreign, "the request window does not move past a dropped event, so it is read again")
		assert.Len(t, loggedPayloadInstances(t, &buf), 2, "one debug and one info line, both from the first read")
	})

	t.Run("counts distinct events that share a timestamp", func(t *testing.T) {
		t.Parallel()

		first := osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())
		second := osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())
		second.EventId = aws.String("another-event")
		scraper := newTestScraperWithClient(eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {first, second},
		}), []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})

		scraper.scrape(t.Context())

		assert.Equal(t, uint64(2), scraper.counts.foreign)
	})

	t.Run("counts an event without an ID every time it is read", func(t *testing.T) {
		t.Parallel()

		client := renamedBoxClient()
		client.events[oldResourceID][0].EventId = nil
		scraper := newTestScraperWithClient(client, []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})

		scraper.scrape(t.Context())
		scraper.scrape(t.Context())

		assert.Equal(t, uint64(2), scraper.counts.foreign, "an overcount is safer than suppressing distinct events")
		assert.Empty(t, scraper.foreignReads)
	})

	t.Run("counts an event that arrives after a newer one", func(t *testing.T) {
		t.Parallel()

		client := renamedBoxClient()
		scraper := newTestScraperWithClient(client, []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})

		first := scraper.result(scraper.scrape(t.Context()))

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, renamedInstance, testEventTime().Add(-10*time.Second)))
		late := scraper.result(scraper.scrape(t.Context()))

		assert.Equal(t, uint64(1), first.counts.foreign)
		assert.Equal(t, uint64(1), late.counts.foreign, "CloudWatch can ingest an event after a newer one")
	})

	t.Run("counts every instance sharing the stream that the event is not for", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			sameResourceID: {osMetricsEventFor(sameResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, sameResourceID),
			testInstance(unchangedPrimaryInstance, sameResourceID),
		})

		scraper.scrape(t.Context())

		assert.Equal(t, uint64(2), scraper.counts.foreign, "each configured instance drops the event on its own")
	})

	t.Run("leaves out an instance with enhanced metrics disabled", func(t *testing.T) {
		t.Parallel()

		disabled := testInstance(unchangedPrimaryInstance, sameResourceID)
		disabled.DisableEnhancedMetrics = true
		client := eventsClient(map[string][]types.FilteredLogEvent{
			sameResourceID: {osMetricsEventFor(sameResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{
			testInstance(blueGreenPrimaryInstance, sameResourceID),
			disabled,
		})

		scraper.scrape(t.Context())

		assert.Equal(t, uint64(1), scraper.counts.foreign)
		assert.Contains(t, scraper.foreignEpisodes, testKey(blueGreenPrimaryInstance))
		assert.NotContains(t, scraper.foreignEpisodes, testKey(unchangedPrimaryInstance))
	})

	t.Run("forgets the events the request window has passed", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {
				osMetricsEventFor(oldResourceID, renamedInstance, testEventTime().Add(-time.Minute)),
				osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, testEventTime()),
			},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})

		scraper.scrape(t.Context())

		require.Equal(t, uint64(1), scraper.counts.foreign)
		assert.Empty(t, scraper.foreignReads, "an event behind the request window is never read again")
	})

	t.Run("counts an event in the millisecond the request window starts in once", func(t *testing.T) {
		t.Parallel()

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
		})
		scraper := newTestScraperWithClient(client, []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})
		scraper.nextStartTime = testEventTime().Add(500 * time.Microsecond)

		scraper.scrape(t.Context())
		scraper.scrape(t.Context())

		assert.Equal(t, uint64(1), scraper.counts.foreign)
	})

	t.Run("drops a foreign event on a scraper built for production", func(t *testing.T) {
		t.Parallel()

		instances := []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)}
		cfg := aws.NewConfig()
		cfg.Region = testRegion
		recorder := &fakeStateRecorder{session: "", states: nil, calls: 0}
		scraper := newScraper(testSession, *cfg, instances, recorder, promlog.New(&promlog.Config{}))
		scraper.svc = renamedBoxClient()
		scraper.stateResolver = &fakeStateResolver{states: nil, err: nil, calls: 0}

		assert.Empty(t, scraper.scrape(t.Context()))
		assert.Equal(t, uint64(1), scraper.counts.foreign)
		assert.True(t, scraper.refreshDue(time.Now()), "the episode brings the refresh forward")
	})

	t.Run("logs a bounded and escaped name", func(t *testing.T) {
		t.Parallel()

		forged := "x\nlevel=error msg=\"forged\" " + strings.Repeat("ü", 200)
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, forged, testEventTime())},
		})

		var buf bytes.Buffer

		scraper := scraperLoggingTo(&buf, client, []sessions.Instance{testInstance(blueGreenPrimaryInstance, oldResourceID)})

		scraper.scrape(t.Context())

		values := loggedPayloadInstances(t, &buf)
		require.NotEmpty(t, values, "the dropped event is logged at debug")

		for _, value := range values {
			assert.True(t, utf8.ValidString(value), "truncation may not split a character")
			assert.LessOrEqual(t, utf8.RuneCountInString(value), maxLoggedPayloadName)
			assert.True(t, strings.HasPrefix(forged, value))
		}

		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			assert.False(t, strings.HasPrefix(line, `level=error msg="forged"`),
				"an AWS-controlled document must not be able to inject a log line")
		}
	})
}

func TestTruncate(t *testing.T) {
	t.Parallel()

	const fourLetters = "abcd"

	for _, testCase := range []struct {
		name  string
		value string
		limit int
		want  string
	}{
		{name: "keeps an empty value", value: "", limit: 4, want: ""},
		{name: "keeps a shorter value", value: "abc", limit: 4, want: "abc"},
		{name: "keeps a value at the limit", value: fourLetters, limit: 4, want: fourLetters},
		{name: "cuts a longer value", value: fourLetters + "e", limit: 4, want: fourLetters},
		{name: "counts characters, not bytes", value: "üüüüü", limit: 4, want: "üüüü"},
		{name: "keeps a multibyte value at the limit", value: "aüü€", limit: 4, want: "aüü€"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, testCase.want, truncate(testCase.value, testCase.limit))
		})
	}
}

const (
	openedLine    = "dropping them"
	confirmedLine = "AWS reports this log stream for the configured instance"
)

// tick runs one round of the scraper's loop: the refresh, then the scrape.
func tick(t *testing.T, scraper *scraper) map[instanceKey]instanceMetrics {
	t.Helper()

	scraper.refreshStates(t.Context())

	return scraper.scrape(t.Context())
}

// elapseMinute advances the scraper's refresh clock by a minute.
func elapseMinute(scraper *scraper) {
	scraper.nextResourceIDRefresh = scraper.nextResourceIDRefresh.Add(-time.Minute)
	scraper.nextEarlyRefresh = scraper.nextEarlyRefresh.Add(-time.Minute)

	for key, episode := range scraper.foreignEpisodes {
		episode.counted = episode.counted.Add(-time.Minute)
		scraper.foreignEpisodes[key] = episode
	}
}

func exhaustEarlyRefreshes(t *testing.T, scraper *scraper) {
	t.Helper()

	for range maxEarlyRefreshes {
		elapseMinute(scraper)
		tick(t, scraper)
	}
}

// foreignScraper returns a scraper logging into buf whose regular refresh is parked, so that any
// resolver call is an early one.
func foreignScraper(
	buf *bytes.Buffer, client *fakeLogsClient, resolver *fakeStateResolver, instances ...sessions.Instance,
) *scraper {
	scraper := scraperLoggingTo(buf, client, instances)
	scraper.stateResolver = resolver

	return scraper
}

func renamedBoxClient() *fakeLogsClient {
	return eventsClient(map[string][]types.FilteredLogEvent{
		oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
	})
}

func assertEarlyRefreshRetried(t *testing.T, states map[string]sessions.InstanceState) {
	t.Helper()

	resolver := &fakeStateResolver{states: states, err: nil, calls: 0}

	var buf bytes.Buffer

	scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

	tick(t, scraper)
	tick(t, scraper)
	require.Equal(t, 1, resolver.calls)
	require.Equal(t, oldResourceID, scraper.instances[0].ResourceID)

	resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)}

	elapseMinute(scraper)
	tick(t, scraper)

	assert.Equal(t, 2, resolver.calls)
	assert.Equal(t, newResourceID, scraper.instances[0].ResourceID,
		"AWS showing the switchover a minute later repoints the instance")
	assert.NotContains(t, buf.String(), confirmedLine)
}

func TestForeignEventEpisodes(t *testing.T) {
	t.Parallel()

	t.Run("repoints the instance at the next scrape", func(t *testing.T) {
		t.Parallel()

		greenEvent := testEventTime().Add(-time.Minute)
		ownEvent := testEventTime()
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, ownEvent)},
			newResourceID: {
				// The promoted box reported the name it had before the switchover.
				osMetricsEventFor(newResourceID, blueGreenPrimaryInstance+"-green-abc", greenEvent),
				osMetricsEventFor(newResourceID, blueGreenPrimaryInstance, ownEvent),
			},
		})
		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))
		collector := configuredCollector(map[instanceKey]storedSample{}, blueGreenPrimaryInstance)

		collector.setMetrics(scraper.result(tick(t, scraper)), time.Now())
		require.Zero(t, resolver.calls)

		collector.setMetrics(scraper.result(tick(t, scraper)), time.Now())

		assert.Equal(t, 1, resolver.calls, "the first foreign event makes the refresh due at the next scrape")
		assert.Equal(t, newResourceID, scraper.instances[0].ResourceID)
		assert.Equal(t, ownEvent, collector.metrics[testKey(blueGreenPrimaryInstance)].eventTime)
		assert.Equal(t, newResourceID, scraper.foreignEpisodes[testKey(blueGreenPrimaryInstance)].resourceID,
			"the repoint ends the old box's episode")
		assert.Equal(t, 2, strings.Count(buf.String(), openedLine),
			"the promoted box's name from before the switchover is an episode of its own")
		assert.NotContains(t, buf.String(), confirmedLine)

		for _, metric := range collect(t, collector) {
			if instance, ok := metric.Labels[instanceLabel]; ok {
				assert.Equal(t, blueGreenPrimaryInstance, instance, metric.Name)
			}
		}
	})

	t.Run("warns once the early refreshes keep the resource ID", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		assert.Empty(t, tick(t, scraper))

		for range maxEarlyRefreshes + 1 {
			elapseMinute(scraper)
			assert.Empty(t, tick(t, scraper))
		}

		assert.Equal(t, maxEarlyRefreshes, resolver.calls, "a confirmed episode waits for the regular refresh")
		assert.Equal(t, 1, strings.Count(buf.String(), openedLine))
		assert.Equal(t, 1, strings.Count(buf.String(), confirmedLine))
		assert.Contains(t, buf.String(), "level=warn")
	})

	t.Run("retries an early refresh that found the resource ID unchanged", func(t *testing.T) {
		t.Parallel()

		assertEarlyRefreshRetried(t, map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)})
	})

	t.Run("retries an early refresh that did not return the instance", func(t *testing.T) {
		t.Parallel()

		assertEarlyRefreshRetried(t, map[string]sessions.InstanceState{})
	})

	t.Run("gives an instance that switches after another its own early refresh", func(t *testing.T) {
		t.Parallel()

		const promotedResourceID = "promoted-resource-id"

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID:  {osMetricsEventFor(oldResourceID, renamedInstance, testEventTime())},
			sameResourceID: {osMetricsEventFor(sameResourceID, unchangedPrimaryInstance, testEventTime())},
		})
		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{
				blueGreenPrimaryInstance: monitoredState(newResourceID),
				unchangedPrimaryInstance: monitoredState(sameResourceID),
			},
			err:   nil,
			calls: 0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver,
			testInstance(blueGreenPrimaryInstance, oldResourceID),
			testInstance(unchangedPrimaryInstance, sameResourceID),
		)

		tick(t, scraper)
		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)
		require.Equal(t, newResourceID, scraper.instances[0].ResourceID)

		client.events[sameResourceID] = []types.FilteredLogEvent{
			osMetricsEventFor(sameResourceID, unchangedPrimaryInstance+"-old1", testEventTime().Add(time.Second)),
		}
		resolver.states[unchangedPrimaryInstance] = monitoredState(promotedResourceID)

		tick(t, scraper)
		elapseMinute(scraper)
		tick(t, scraper)

		assert.Equal(t, 2, resolver.calls)
		assert.Equal(t, promotedResourceID, scraper.instances[1].ResourceID,
			"the early refresh of one instance does not hold back the next instance's for a refresh interval")
	})

	t.Run("keeps the regular refresh on its schedule", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))
		scraper.nextResourceIDRefresh = time.Now().Add(time.Minute)

		tick(t, scraper)
		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)
		require.Empty(t, scraper.foreignEpisodes)

		elapseMinute(scraper)
		tick(t, scraper)

		assert.Equal(t, 2, resolver.calls, "an early refresh does not put the regular one off")
	})

	t.Run("spaces an early refresh from the regular refresh before it", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)

		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)

		tick(t, scraper)
		assert.Equal(t, 1, resolver.calls, "the regular refresh is one of the episode's refreshes and starts the spacing")

		elapseMinute(scraper)
		tick(t, scraper)
		assert.Equal(t, 2, resolver.calls, "the episode asks again once the spacing has passed")
	})

	t.Run("asks again after a regular refresh right after an early one", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)
		elapseMinute(scraper)
		tick(t, scraper)
		require.Equal(t, 2, resolver.calls)

		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)
		require.Equal(t, 3, resolver.calls)
		assert.NotContains(t, buf.String(), confirmedLine, "a refresh right after an early one is not another try")

		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)}

		elapseMinute(scraper)
		tick(t, scraper)

		assert.Equal(t, 4, resolver.calls)
		assert.Equal(t, newResourceID, scraper.instances[0].ResourceID,
			"AWS showing the switchover a minute later repoints the instance")
	})

	t.Run("asks again after backoff retries right after an early one", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    errDescribeFailed,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)

		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		resolver.err = nil
		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)
		require.Equal(t, 3, resolver.calls)
		require.Zero(t, scraper.refreshBackoff)
		assert.NotContains(t, buf.String(), confirmedLine, "retries right after an early refresh are not further tries")

		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)}

		elapseMinute(scraper)
		tick(t, scraper)

		assert.Equal(t, 4, resolver.calls)
		assert.Equal(t, newResourceID, scraper.instances[0].ResourceID,
			"AWS showing the switchover a minute later repoints the instance")
	})

	t.Run("does not warn again on the regular refresh", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)
		require.Equal(t, 1, strings.Count(buf.String(), confirmedLine))

		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		assert.Equal(t, maxEarlyRefreshes+1, resolver.calls)
		assert.Equal(t, 1, strings.Count(buf.String(), confirmedLine), "a confirmed episode is reported once")
	})

	t.Run("starts over when the document names yet another instance", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		client := renamedBoxClient()
		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)
		require.Equal(t, maxEarlyRefreshes, resolver.calls)

		client.events[oldResourceID] = []types.FilteredLogEvent{
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance+"-old2", testEventTime().Add(time.Second)),
		}

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)

		assert.Equal(t, 2*maxEarlyRefreshes, resolver.calls)
		assert.Equal(t, 2, strings.Count(buf.String(), confirmedLine))
	})

	t.Run("asks once for every instance a scrape found foreign events for", func(t *testing.T) {
		t.Parallel()

		streams := resourceIDs(3)
		events := make(map[string][]types.FilteredLogEvent, len(streams))
		instances := make([]sessions.Instance, 0, len(streams))
		states := make(map[string]sessions.InstanceState, len(streams))

		for _, stream := range streams {
			events[stream] = []types.FilteredLogEvent{osMetricsEventFor(stream, stream+"-old1", testEventTime())}
			instances = append(instances, testInstance(stream, stream))
			states[stream] = monitoredState(stream)
		}

		resolver := &fakeStateResolver{states: states, err: nil, calls: 0}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, eventsClient(events), resolver, instances...)

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)

		assert.Equal(t, maxEarlyRefreshes, resolver.calls)
		assert.Equal(t, len(streams), strings.Count(buf.String(), confirmedLine))
	})

	t.Run("keeps the backoff of a failed refresh", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{states: nil, err: errDescribeFailed, calls: 0}

		var buf bytes.Buffer

		client := renamedBoxClient()
		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)
		require.Positive(t, scraper.refreshBackoff)

		// A new episode inside the backoff may not cut it short either.
		client.events[oldResourceID] = []types.FilteredLogEvent{
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance+"-old2", testEventTime().Add(time.Second)),
		}
		scraper.nextEarlyRefresh = time.Time{}

		tick(t, scraper)
		tick(t, scraper)

		assert.Equal(t, 1, resolver.calls, "a foreign event must not turn a failing refresh into one per scrape")
		assert.Equal(t, 2, strings.Count(buf.String(), openedLine), "an episode is reported when it opens")
		assert.NotContains(t, buf.String(), confirmedLine, "a failed refresh confirms nothing")

		resolver.err = nil
		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)}
		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		for range maxEarlyRefreshes - 1 {
			elapseMinute(scraper)
			tick(t, scraper)
		}

		assert.Equal(t, maxEarlyRefreshes+1, resolver.calls)
		assert.Equal(t, 1, strings.Count(buf.String(), confirmedLine),
			"the backed-off refresh is one of the episode's refreshes")
	})

	t.Run("settles what a partial refresh returned", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)},
			err:    errDescribeFailed,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)

		assert.Equal(t, 1, resolver.calls)
		assert.Equal(t, newResourceID, scraper.instances[0].ResourceID)
		assert.Empty(t, scraper.foreignEpisodes, "a page that was read is authoritative for the instances on it")
	})

	t.Run("warns on the resource ID partial refreshes kept", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    errDescribeFailed,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)

		for range maxEarlyRefreshes {
			elapseMinute(scraper)

			scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

			tick(t, scraper)
		}

		assert.Equal(t, maxEarlyRefreshes, resolver.calls)
		assert.Equal(t, 1, strings.Count(buf.String(), confirmedLine),
			"a page that was read is authoritative for the instances on it")
	})

	t.Run("stops asking for an instance the refreshes do not return", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{states: map[string]sessions.InstanceState{}, err: nil, calls: 0}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)

		for range maxEarlyRefreshes + 1 {
			elapseMinute(scraper)
			tick(t, scraper)
		}

		assert.Equal(t, maxEarlyRefreshes, resolver.calls)
		assert.NotContains(t, buf.String(), confirmedLine)
	})

	t.Run("does not refresh while the instance's own event comes last", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{states: nil, err: nil, calls: 0}
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {
				osMetricsEventFor(oldResourceID, renamedInstance, testEventTime().Add(-time.Minute)),
				osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, testEventTime()),
			},
		})

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		assert.NotEmpty(t, tick(t, scraper))
		tick(t, scraper)

		assert.Zero(t, resolver.calls)
		assert.Equal(t, 1, strings.Count(buf.String(), openedLine), "an episode is reported even when no refresh follows")

		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)}
		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		assert.Equal(t, 1, resolver.calls)
		assert.NotContains(t, buf.String(), confirmedLine, "the stream reports the instance after all")
	})

	t.Run("does not warn when the instance's own event follows the early refreshes", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{states: map[string]sessions.InstanceState{}, err: nil, calls: 0}
		client := renamedBoxClient()

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)
		require.Equal(t, maxEarlyRefreshes, resolver.calls)

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, testEventTime().Add(time.Second)))

		tick(t, scraper)

		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)}
		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		assert.Equal(t, maxEarlyRefreshes+1, resolver.calls)
		assert.NotContains(t, buf.String(), confirmedLine, "the stream reports the instance after all")
	})

	t.Run("reports instances whose stream interleaves their events once", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{
				blueGreenPrimaryInstance: monitoredState(sameResourceID),
				unchangedPrimaryInstance: monitoredState(sameResourceID),
			},
			err:   nil,
			calls: 0,
		}
		client := eventsClient(map[string][]types.FilteredLogEvent{})

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver,
			testInstance(blueGreenPrimaryInstance, sameResourceID),
			testInstance(unchangedPrimaryInstance, sameResourceID),
		)

		for scrape := range 10 {
			newest := testEventTime().Add(time.Duration(scrape) * 3 * time.Second)
			client.events[sameResourceID] = []types.FilteredLogEvent{
				osMetricsEventFor(sameResourceID, blueGreenPrimaryInstance, newest.Add(-2*time.Second)),
				osMetricsEventFor(sameResourceID, unchangedPrimaryInstance, newest.Add(-time.Second)),
				osMetricsEventFor(sameResourceID, blueGreenPrimaryInstance, newest),
			}

			elapseMinute(scraper)
			tick(t, scraper)
		}

		assert.Equal(t, maxEarlyRefreshes, resolver.calls, "a settled episode is not asked for again")
		assert.Equal(t, 2, strings.Count(buf.String(), openedLine), "one episode per instance")
		assert.Equal(t, 1, strings.Count(buf.String(), confirmedLine),
			"only the instance whose stream ends on another name is reported")
	})

	t.Run("caps the early refreshes of a name that keeps changing", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}
		client := eventsClient(map[string][]types.FilteredLogEvent{})

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		for scrape := range 10 {
			name := fmt.Sprintf("%s-old%d", blueGreenPrimaryInstance, scrape%2+1)
			client.events[oldResourceID] = []types.FilteredLogEvent{
				osMetricsEventFor(oldResourceID, name, testEventTime().Add(time.Duration(scrape)*time.Second)),
			}

			tick(t, scraper)
		}

		assert.Equal(t, 1, resolver.calls, "DescribeDBInstances lists the whole region, so it may not run every scrape")

		elapseMinute(scraper)

		client.events[oldResourceID] = []types.FilteredLogEvent{
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance+"-old3", testEventTime().Add(time.Minute)),
		}

		tick(t, scraper)
		tick(t, scraper)

		assert.Equal(t, 2, resolver.calls, "the cap lifts within a minute")
	})

	t.Run("tells apart names that differ beyond the logged length", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}
		prefix := strings.Repeat("x", maxLoggedPayloadName)

		var buf bytes.Buffer

		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, prefix+"-a", testEventTime())},
		})
		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)

		client.events[oldResourceID] = []types.FilteredLogEvent{
			osMetricsEventFor(oldResourceID, prefix+"-b", testEventTime().Add(time.Second)),
		}
		scraper.nextEarlyRefresh = time.Time{}

		tick(t, scraper)
		tick(t, scraper)

		assert.Equal(t, 2, resolver.calls, "another name is another episode, however long the names")
	})

	t.Run("lets the instance's own event follow one dated far ahead", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{states: nil, err: nil, calls: 0}
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, time.Now().Add(90*time.Minute))},
		})

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		scraper.scrape(t.Context())

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance, time.Now().Add(2*clockSkewReportThreshold)))

		scraper.scrape(t.Context())

		tick(t, scraper)
		tick(t, scraper)

		assert.Zero(t, resolver.calls, "a timestamp beyond the clock skew threshold says more about the clocks")
	})

	t.Run("opens an episode for another name after one dated far ahead", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}
		client := eventsClient(map[string][]types.FilteredLogEvent{
			oldResourceID: {osMetricsEventFor(oldResourceID, renamedInstance, time.Now().Add(90*time.Minute))},
		})

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, client, resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		tick(t, scraper)
		require.Equal(t, 1, resolver.calls)

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance+"-old2", time.Now().Add(2*clockSkewReportThreshold)))
		scraper.nextEarlyRefresh = time.Time{}

		tick(t, scraper)
		tick(t, scraper)

		assert.Equal(t, 2, resolver.calls)
		assert.Equal(t, 2, strings.Count(buf.String(), openedLine))
		assert.Equal(t, uint64(2), scraper.counts.foreign, "the event dated ahead is read again but counted once")
	})

	t.Run("does not reopen an episode for a late event naming an earlier name", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		client := renamedBoxClient()
		scraper := foreignScraper(&buf, client, &fakeStateResolver{states: nil, err: nil, calls: 0},
			testInstance(blueGreenPrimaryInstance, oldResourceID))

		scraper.scrape(t.Context())

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, blueGreenPrimaryInstance+"-old2", testEventTime().Add(time.Second)))

		scraper.scrape(t.Context())

		client.events[oldResourceID] = append(client.events[oldResourceID],
			osMetricsEventFor(oldResourceID, renamedInstance, testEventTime().Add(-10*time.Second)))

		scraper.scrape(t.Context())

		assert.Equal(t, 2, strings.Count(buf.String(), openedLine))
		assert.Equal(t, blueGreenPrimaryInstance+"-old2",
			scraper.foreignEpisodes[testKey(blueGreenPrimaryInstance)].payloadName)
		assert.Equal(t, uint64(3), scraper.counts.foreign)
	})

	t.Run("ends a confirmed episode when the regular refresh repoints the instance", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeStateResolver{
			states: map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(oldResourceID)},
			err:    nil,
			calls:  0,
		}

		var buf bytes.Buffer

		scraper := foreignScraper(&buf, renamedBoxClient(), resolver, testInstance(blueGreenPrimaryInstance, oldResourceID))

		tick(t, scraper)
		exhaustEarlyRefreshes(t, scraper)
		require.Equal(t, 1, strings.Count(buf.String(), confirmedLine))

		resolver.states = map[string]sessions.InstanceState{blueGreenPrimaryInstance: monitoredState(newResourceID)}
		scraper.nextResourceIDRefresh = time.Now().Add(-time.Second)

		tick(t, scraper)

		assert.Empty(t, scraper.foreignEpisodes)
	})
}
