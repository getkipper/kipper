package handlers

import (
	"log"
	"sync"
)

// maxQueuedAlerts counts pending alerts and the batch in progress. The queue
// accepts the entire batch that reaches or exceeds the limit. Subsequent
// batches go only to the bell until the count drops below the limit.
const maxQueuedAlerts = 200

// Separate queues keep slow routine deliveries from delaying security alerts.
var alertDeliveries, securityDeliveries deliveryQueue

// deliveryQueue processes batches in order on one goroutine until the queue
// drains. Pending deliveries are lost on shutdown.
type deliveryQueue struct {
	mu      sync.Mutex
	pending []queuedDelivery
	queued  int
	running bool

	// Only the worker accesses health, so it persists across batches
	// without locking.
	health channelHealth
}

// channelHealth tracks retryable failures until Slack or the affected email
// address accepts another alert.
type channelHealth struct {
	slackDown bool
	mailDown  map[string]bool
}

func (h *channelHealth) markMail(address string, down bool) {
	if h.mailDown == nil {
		h.mailDown = make(map[string]bool)
	}
	if !down {
		delete(h.mailDown, address)
		return
	}
	h.mailDown[address] = true
}

type queuedDelivery struct {
	alerts  int
	deliver func()
}

// add queues the delivery of a number of alerts and returns at once. It returns
// false when the queue is full.
func (q *deliveryQueue) add(alerts int, deliver func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queued >= maxQueuedAlerts {
		log.Printf("alerts: the queue is full with %d alerts in progress or pending, so the next %d will appear only in the console bell", q.queued, alerts)
		return false
	}
	q.pending = append(q.pending, queuedDelivery{alerts: alerts, deliver: deliver})
	q.queued += alerts
	if !q.running {
		q.running = true
		go q.run()
	}
	return true
}

func (q *deliveryQueue) run() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		next := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()

		next.deliver()

		q.mu.Lock()
		q.queued -= next.alerts
		q.mu.Unlock()
	}
}
