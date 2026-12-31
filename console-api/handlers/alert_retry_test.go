package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/console-api/internal/deliver"
)

var errSlackDown = errors.New("slack returned status 503")

var twoPauses = []time.Duration{time.Millisecond, time.Millisecond}

// recorder captures Slack attempts, email recipients and message bodies.
type recorder struct {
	posts  []string
	emails []string
	bodies []string
}

func (r *recorder) delivery(slack func(attempt int) error, email func(attempt int) error) batchDelivery {
	return batchDelivery{
		route: DeliverySlack, pauses: twoPauses, emailFallback: func(context.Context) bool { return true },
		admins: func() []string { return []string{"ops@example.com"} },
		sendSlack: func(_ context.Context, a Alert) error {
			r.posts = append(r.posts, a.App)
			return slack(len(r.posts))
		},
		sendEmail: func(_ context.Context, to, _, body string) error {
			r.emails = append(r.emails, to)
			r.bodies = append(r.bodies, body)
			return email(len(r.emails))
		},
	}
}

func always(err error) func(int) error { return func(int) error { return err } }

func untilAttempt(n int, err error) func(int) error {
	return func(attempt int) error {
		if attempt < n {
			return err
		}
		return nil
	}
}

func TestSlackIsRetriedAndTheAlertArrivesOnce(t *testing.T) {
	var r recorder
	failure := r.delivery(untilAttempt(3, errSlackDown), always(nil)).deliver(context.Background(), []Alert{{App: "db"}})
	assert.Nil(t, failure)
	assert.Len(t, r.posts, 3)
	assert.Empty(t, r.emails)
}

func TestSlackThatStaysDownFallsBackToEmail(t *testing.T) {
	var r recorder
	failure := r.delivery(always(errSlackDown), always(nil)).deliver(context.Background(), []Alert{{App: "db"}, {App: "web"}})
	require.NotNil(t, failure)
	assert.Equal(t, DeliveryFailure{Time: failure.Time, Channel: DeliverySlack, Reason: "slack returned status 503", Emailed: true}, *failure)
	assert.Equal(t, []string{"db", "db", "db", "web"}, r.posts, "a channel that used up its retries gets one attempt per alert")
	require.Len(t, r.bodies, 2)
	assert.Contains(t, r.bodies[0], "posting it to Slack failed")
	assert.NotContains(t, r.bodies[0], "no Slack webhook is configured")
}

// TestALaterBatchDoesNotRepeatTheRetriesOfAnOutage checks that repeated Slack
// retries do not delay fallback email during an outage.
func TestALaterBatchDoesNotRepeatTheRetriesOfAnOutage(t *testing.T) {
	var r recorder
	down := true
	slack := func(int) error {
		if down {
			return errSlackDown
		}
		return nil
	}
	var health channelHealth
	batch := func(app string, fallback bool) {
		d := r.delivery(slack, always(nil))
		d.health = &health
		d.emailConfirmed = func(context.Context) bool { return fallback }
		d.deliver(context.Background(), []Alert{{App: app}})
	}
	batch("a", true)
	batch("b", true)
	assert.Equal(t, []string{"a", "a", "a", "b"}, r.posts)
	require.Len(t, r.emails, 2)
	batch("c", false)
	assert.Equal(t, []string{"c", "c", "c"}, r.posts[4:], "email that may not be configured is no reason to skip the retries")

	down = false
	batch("d", true)
	down = true
	batch("e", true)
	assert.Equal(t, []string{"d", "e", "e", "e"}, r.posts[7:], "a success restores the retries")
}

func TestALaterBatchDoesNotRepeatTheRetriesOfADeadAddress(t *testing.T) {
	sent := map[string]int{}
	var health channelHealth
	for range 2 {
		d := batchDelivery{
			route: DeliveryEmail, pauses: twoPauses, health: &health,
			admins: func() []string { return []string{"broken@example.com", "ops@example.com"} },
			sendEmail: func(_ context.Context, to, _, _ string) error {
				sent[to]++
				if to == "broken@example.com" {
					return errSendFailed
				}
				return nil
			},
		}
		d.deliver(context.Background(), []Alert{{App: "db"}})
	}
	assert.Equal(t, map[string]int{"broken@example.com": 4, "ops@example.com": 2}, sent)
}

func TestTheQueueRemembersAnOutageBetweenBatches(t *testing.T) {
	alertDeliveries.health = channelHealth{}
	t.Cleanup(func() { alertDeliveries.health = channelHealth{} })
	var posts, batches atomic.Int32
	useDelivery(t, func(context.Context, kubernetes.Interface) batchDelivery {
		return batchDelivery{route: DeliverySlack, pauses: twoPauses,
			emailFallback:  func(context.Context) bool { return true },
			emailConfirmed: func(context.Context) bool { return true },
			admins:         func() []string { return []string{"ops@example.com"} },
			sendSlack:      func(context.Context, Alert) error { posts.Add(1); return errSlackDown },
			sendEmail:      func(context.Context, string, string, string) error { batches.Add(1); return nil }}
	})
	client := fake.NewClientset()
	for n := range int32(2) {
		require.NoError(t, AddAlerts(context.Background(), client, []Alert{{App: "db"}}))
		require.Eventually(t, func() bool { return batches.Load() == n+1 }, 5*time.Second, time.Millisecond)
	}
	assert.Equal(t, int32(4), posts.Load())
}

func TestSlackThatRecoversWithinABatchIsRetriedAgain(t *testing.T) {
	var r recorder
	outcomes := []error{errSlackDown, errSlackDown, errSlackDown, nil, errSlackDown, nil}
	failure := r.delivery(func(n int) error { return outcomes[n-1] }, always(nil)).
		deliver(context.Background(), []Alert{{App: "a"}, {App: "b"}, {App: "c"}})
	assert.Equal(t, []string{"a", "a", "a", "b", "c", "c"}, r.posts)
	assert.Len(t, r.emails, 1)
	assert.Nil(t, failure, "the latest alert arrived")
}

func TestARejectedWebhookIsNotRetried(t *testing.T) {
	var r recorder
	r.delivery(always(deliver.Final(errors.New("slack returned status 404"))), always(nil)).deliver(context.Background(), []Alert{{App: "db"}})
	assert.Len(t, r.posts, 1)
	assert.Len(t, r.emails, 1)
}

func TestSlackThatAsksForALongWaitIsLeftAloneForTheRestOfTheBatch(t *testing.T) {
	var r recorder
	r.delivery(always(deliver.Throttled(errors.New("slack returned status 429"), time.Hour)), always(nil)).
		deliver(context.Background(), []Alert{{App: "db"}, {App: "web"}})
	assert.Equal(t, []string{"db"}, r.posts)
	assert.Len(t, r.emails, 2)
}

func TestAShortPauseSlackAsksForDoesNotCostTheNextAlert(t *testing.T) {
	var r recorder
	busy := deliver.Throttled(errSlackDown, 30*time.Millisecond)
	var last time.Time
	d := r.delivery(func(n int) error {
		since := time.Since(last)
		last = time.Now()
		if n <= 3 {
			return busy
		}
		assert.GreaterOrEqual(t, since, 30*time.Millisecond)
		return nil
	}, always(nil))
	assert.Nil(t, d.deliver(context.Background(), []Alert{{App: "db"}, {App: "web"}}))
	assert.Equal(t, []string{"db", "db", "db", "web"}, r.posts)

	r = recorder{}
	d = r.delivery(always(busy), always(nil))
	d.deliver(context.Background(), []Alert{{App: "a"}, {App: "b"}, {App: "c"}})
	assert.Equal(t, []string{"a", "a", "a", "b"}, r.posts, "a webhook that keeps asking for time is left alone")
	assert.Len(t, r.emails, 3)
}

func TestARemovedAdminGetsNoRetry(t *testing.T) {
	var sent []string
	current := []string{"former@example.com", "ops@example.com"}
	d := batchDelivery{
		route: DeliveryEmail, pauses: twoPauses,
		admins: func() []string { return current },
		sendEmail: func(_ context.Context, to, _, _ string) error {
			sent = append(sent, to)
			if to == "former@example.com" {
				current = []string{"ops@example.com"}
				return errSendFailed
			}
			return nil
		},
	}
	assert.Nil(t, d.deliver(context.Background(), []Alert{{App: "db"}}))
	assert.Equal(t, []string{"former@example.com", "ops@example.com"}, sent)
}

func TestWithoutEmailAFailedPostIsOnlyReported(t *testing.T) {
	var r recorder
	d := r.delivery(always(errSlackDown), always(nil))
	d.emailFallback = nil
	failure := d.deliver(context.Background(), []Alert{{App: "db"}})
	require.NotNil(t, failure)
	assert.False(t, failure.Emailed)
	assert.Empty(t, r.emails)
}

func TestEmailIsRetriedPerAddress(t *testing.T) {
	var sent []string
	d := batchDelivery{
		route: DeliveryEmail, pauses: twoPauses,
		admins: func() []string { return []string{"broken@example.com", "ops@example.com"} },
		sendEmail: func(_ context.Context, to, _, _ string) error {
			sent = append(sent, to)
			if to == "broken@example.com" {
				return errSendFailed
			}
			return nil
		},
	}
	failure := d.deliver(context.Background(), []Alert{{App: "db"}, {App: "web"}})
	assert.Equal(t, []string{"broken@example.com", "broken@example.com", "broken@example.com", "ops@example.com", "broken@example.com", "ops@example.com"}, sent)
	require.NotNil(t, failure)
	assert.Equal(t, DeliveryEmail, failure.Channel)
	assert.Equal(t, "email to 1 of 2 admins failed: alert delivery failed", failure.Reason)
}

// TestAMessageThatCannotBeRepeatedLeavesTheNextOneItsRetries checks that a
// permanent rejection affects only that message.
func TestAMessageThatCannotBeRepeatedLeavesTheNextOneItsRetries(t *testing.T) {
	var r recorder
	outcomes := []error{&textproto.Error{Code: 554, Msg: "message rejected"}, errSendFailed, nil}
	d := r.delivery(nil, func(n int) error { return outcomes[n-1] })
	d.route = DeliveryEmail
	assert.Nil(t, d.deliver(context.Background(), []Alert{{App: "db"}, {App: "web"}}))
	assert.Len(t, r.emails, 3)
}

func TestAnAlertNobodyTookIsAFailure(t *testing.T) {
	current := []string{"former@example.com"}
	d := batchDelivery{
		route: DeliveryEmail, pauses: twoPauses,
		admins: func() []string { return current },
		sendEmail: func(context.Context, string, string, string) error {
			current = []string{"ops@example.com"}
			return errSendFailed
		},
	}
	assert.NotNil(t, d.deliver(context.Background(), []Alert{{App: "db"}}))
}

func TestAnUnreadableWebhookIsReadAgain(t *testing.T) {
	ctx := context.Background()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts.Add(1) }))
	t.Cleanup(server.Close)
	client := fake.NewClientset(slackSecret(server.URL))
	reads := 0
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		return reads <= 2, nil, errors.New("the API server is not answering")
	})
	d := deliveryFor(ctx, client)
	d.pauses = twoPauses
	assert.Nil(t, d.deliver(ctx, []Alert{{App: "db"}}))
	assert.Equal(t, int32(1), posts.Load())
}

func TestUnreadableEmailSettingsAreReadAgain(t *testing.T) {
	withAdmin(t)
	ctx := context.Background()
	client := fake.NewClientset()
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return action.(k8stesting.GetAction).GetName() == smtpSecretName, nil, errors.New("the API server is not answering")
	})
	assert.Equal(t, DeliveryEmail, deliveryFor(ctx, client).route)
	assert.True(t, deliveryFor(ctx, client).emailFallback(ctx))
	assert.False(t, deliveryFor(ctx, client).emailConfirmed(ctx))
	assert.ErrorContains(t, deliveryFor(ctx, client).sendEmail(ctx, "ops@example.com", "", ""), "reading the SMTP settings")
	assert.Equal(t, DeliveryNowhere, deliveryFor(ctx, fake.NewClientset()).route)
}

func TestDeliveryLogsNameNoRecipient(t *testing.T) {
	var out bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(prev) })
	var r recorder
	d := r.delivery(always(errSlackDown), func(n int) error {
		if n == 1 {
			panic("boom")
		}
		return errSendFailed
	})
	d.deliver(context.Background(), []Alert{{Namespace: "shop", App: "db"}, {Namespace: "shop", App: "web"}})
	assert.Contains(t, out.String(), "shop/db")
	assert.NotContains(t, out.String(), "ops@example.com")
}

func TestDeliveryForFallsBackOnlyToAWorkingEmailRoute(t *testing.T) {
	withAdmin(t)
	ctx := context.Background()
	webhook := slackSecret("https://hooks.example.com/abc")
	client := newFakeClient(webhook)
	d := deliveryFor(ctx, client)
	assert.Equal(t, deliver.DefaultPauses, d.pauses)
	assert.False(t, d.emailFallback(ctx), "no mail server")
	_, err := client.CoreV1().Secrets(smtpSecretNamespace).Create(ctx, smtpSecret(t, "smtp.example.com"), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.True(t, d.emailFallback(ctx), "the settings count at the time of the fallback")
	SetAdminRecipients(func() []string { return nil })
	assert.False(t, d.emailFallback(ctx), "nobody to email")
}

func TestARetryUsesTheWebhookConfiguredNow(t *testing.T) {
	ctx := context.Background()
	var posts []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { posts = append(posts, r.URL.Path) }))
	t.Cleanup(server.Close)
	client := fake.NewClientset(slackSecret(server.URL + "/old"))
	d := deliveryFor(ctx, client)
	secrets := client.CoreV1().Secrets(slackSecretNamespace)
	_, err := secrets.Update(ctx, slackSecret(server.URL+"/new"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, d.sendSlack(ctx, Alert{}))
	assert.Equal(t, []string{"/new"}, posts)

	unreadable := true
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return unreadable, nil, errors.New("the API server is not answering")
	})
	require.NoError(t, d.sendSlack(ctx, Alert{}))
	assert.Equal(t, []string{"/new", "/new"}, posts, "an outage does not bring the replaced webhook back")
	unreadable = false

	require.NoError(t, secrets.Delete(ctx, slackSecretName, metav1.DeleteOptions{}))
	assert.True(t, deliver.IsFinal(d.sendSlack(ctx, Alert{})))
	assert.Len(t, posts, 2)
}

func TestEmailBodySaysWhyItIsAnEmail(t *testing.T) {
	_, body := alertEmail(Alert{App: "db"}, noWebhookNote)
	assert.Contains(t, body, "no Slack webhook is configured")
}

func useDelivery(t *testing.T, build func(context.Context, kubernetes.Interface) batchDelivery) {
	t.Helper()
	restore := deliveryBuilder
	setDeliveryBuilder(build)
	t.Cleanup(func() { setDeliveryBuilder(restore) })
}

func TestASlowChannelNeitherBlocksAddAlertsNorPilesUpSends(t *testing.T) {
	release := make(chan struct{})
	var running, most, sent atomic.Int32
	useDelivery(t, func(context.Context, kubernetes.Interface) batchDelivery {
		return batchDelivery{route: DeliverySlack, sendSlack: func(context.Context, Alert) error {
			most.Store(max(most.Load(), running.Add(1)))
			<-release
			running.Add(-1)
			sent.Add(1)
			return nil
		}}
	})
	client := fake.NewClientset()
	start := time.Now()
	for range 5 {
		require.NoError(t, AddAlerts(context.Background(), client, []Alert{{App: "db"}}))
	}
	assert.Less(t, time.Since(start), time.Second)
	close(release)
	require.Eventually(t, func() bool { return sent.Load() == 5 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), most.Load())
}

func TestDeliveryQueueIsBounded(t *testing.T) {
	var q deliveryQueue
	release := make(chan struct{})
	var ran sync.WaitGroup
	accepted := 0
	for range maxQueuedAlerts {
		ran.Add(1)
		if !q.add(10, func() { defer ran.Done(); <-release }) {
			ran.Done()
			break
		}
		accepted++
	}
	assert.LessOrEqual(t, accepted*10, maxQueuedAlerts)
	assert.Greater(t, accepted, 1)
	close(release)
	ran.Wait()
	done := make(chan struct{})
	require.Eventually(t, func() bool { return q.add(1, func() { close(done) }) }, 5*time.Second, time.Millisecond, "a drained queue accepts alerts again")
	<-done
}

func TestSecurityAlertsDoNotFallBackToEmail(t *testing.T) {
	posted, emailed := make(chan struct{}, 4), make(chan struct{}, 4)
	useDelivery(t, func(context.Context, kubernetes.Interface) batchDelivery {
		return batchDelivery{route: DeliverySlack, emailFallback: func(context.Context) bool { return true },
			admins:    func() []string { return []string{"ops@example.com"} },
			sendSlack: func(context.Context, Alert) error { posted <- struct{}{}; return errSlackDown },
			sendEmail: func(context.Context, string, string, string) error { emailed <- struct{}{}; return nil }}
	})
	client := fake.NewClientset()
	StoreSecurityAlert(context.Background(), client, Alert{Action: "security"})
	<-posted
	require.Eventually(t, func() bool { return lastDeliveryFailure(context.Background(), client) != nil }, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, emailed, "the security notifier sends its own email")
}

func TestLastDeliveryFailureIsShownUntilADeliverySucceeds(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset(slackSecret("https://hooks.example.com" + webhookPath))
	var broken atomic.Bool
	broken.Store(true)
	useDelivery(t, func(context.Context, kubernetes.Interface) batchDelivery {
		return batchDelivery{route: DeliverySlack, sendSlack: func(context.Context, Alert) error {
			if broken.Load() {
				return errSlackDown
			}
			return nil
		}}
	})
	shown := func() *DeliveryFailure {
		w := httptest.NewRecorder()
		(&AlertDelivery{Client: client}).Get(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/alert-delivery", nil))
		var got alertDeliveryResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got.LastFailure
	}
	assert.Nil(t, shown())

	require.NoError(t, AddAlerts(ctx, client, []Alert{{App: "db"}}))
	require.Eventually(t, func() bool { return shown() != nil }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, "slack returned status 503", shown().Reason)
	stored, err := StoredAlerts(ctx, client)
	require.NoError(t, err)
	assert.Len(t, stored, 1, "recording a failure keeps the alerts")

	broken.Store(false)
	require.NoError(t, AddAlerts(ctx, client, []Alert{{App: "db"}}))
	require.Eventually(t, func() bool { return shown() == nil }, 5*time.Second, 5*time.Millisecond)
}

func TestAFailureOfAnotherChannelIsNotShown(t *testing.T) {
	withAdmin(t)
	client := newFakeClient(smtpSecret(t, "smtp.example.com"))
	recordDelivery(context.Background(), client, DeliverySlack, &DeliveryFailure{Channel: DeliverySlack, Reason: "slack returned status 404"})
	w := httptest.NewRecorder()
	(&AlertDelivery{Client: client}).Get(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/alert-delivery", nil))
	assert.NotContains(t, w.Body.String(), "last_failure")
}

func TestANewWebhookClearsTheLastFailure(t *testing.T) {
	ctx := context.Background()
	client := newFakeClient(slackSecret("https://hooks.example.com/old"))
	recordDelivery(ctx, client, DeliverySlack, &DeliveryFailure{Channel: DeliverySlack, Reason: "slack returned status 404"})
	save := func(url string) {
		body, err := json.Marshal(slackUpdateRequest{WebhookURL: url})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		(&Slack{Client: client}).Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/slack", bytes.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
	}
	save("https://hooks.example.com/old")
	assert.NotNil(t, lastDeliveryFailure(ctx, client), "saving the same webhook fixes nothing")
	save("https://hooks.example.com/new")
	assert.Nil(t, lastDeliveryFailure(ctx, client))
	_, err := client.CoreV1().ConfigMaps(alertsNamespace).Get(ctx, alertsConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
}
