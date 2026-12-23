package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/delivery-much/dm-go/logger"
)

// SubscribeHandler signature of func to handler/execute in sub message
type SubscribeHandler func(ctx context.Context, msg *Message) error

// Message represents the message/event receive in consumer of RabbitMQ with the body and all fields of delivered message
type Message struct {
	Delivery amqp.Delivery
	Body     []byte
}

// Publishing is the message to be published. It is an alias of amqp091.Publishing,
// so callers can set Body, ContentType, Headers, DeliveryMode and so on without importing the driver.
type Publishing = amqp.Publishing

// Table is an alias of amqp091.Table, used for exchange, queue and consumer arguments.
type Table = amqp.Table

// Middleware wraps a SubscribeHandler, for example to add tracing, metrics or logging context.
// Middlewares run in the order they are given: the first one is the outermost.
type Middleware func(next SubscribeHandler) SubscribeHandler

// ErrRequeue is the sentinel error that tells a manual-ack consumer to nack the message
// with requeue, so the broker delivers it again. Wrap the cause with Requeue to keep it.
var ErrRequeue = errors.New("rabbitmq: requeue message")

// Requeue wraps err so that a manual-ack consumer nacks the message with requeue.
// errors.Is(Requeue(err), ErrRequeue) and errors.Is(Requeue(err), err) are both true.
func Requeue(err error) error {
	if err == nil {
		return ErrRequeue
	}
	return fmt.Errorf("%w: %w", ErrRequeue, err)
}

// ErrDeferAck is the sentinel error that tells a manual-ack consumer to neither ack nor nack
// the message: the handler takes ownership of the delivery and must call msg.Delivery.Ack or
// msg.Delivery.Nack itself later, for example after a batch of buffered messages is processed.
//
// It is not treated as a failure: nothing is logged and the consumer span is not marked as
// error. The span ends when the handler returns, so it covers only the hand-off of the message,
// not the deferred processing. The handler ctx is also cancelled at that point; use
// context.WithoutCancel(ctx) to keep its trace and log fields for the deferred work.
//
// Unacked messages count against Consume.PrefetchCount, so the prefetch must be zero (unlimited)
// or at least the number of messages the handler holds before acking.
//
// A delivery held across the loss of its channel can no longer be settled, see ErrStaleDelivery.
var ErrDeferAck = errors.New("rabbitmq: ack deferred to the handler")

// ErrStaleDelivery is returned by msg.Delivery.Ack, Nack and Reject when the channel that
// delivered the message was lost before the message was settled. The broker has already put the
// message back in the queue and delivers it again, so nothing is sent: delivery tags restart
// with every channel, and the old tag would settle a different message on the new one.
var ErrStaleDelivery = errors.New("rabbitmq: delivery from a channel that was lost")

// ErrConsumerStopped is returned by Ping when a consumer lost its channel and was not registered
// again, while the connection itself is open: either the attempts were exhausted, or the
// reconnection was disabled by WithReconnectionWhen when the channel was lost. The consumer no
// longer receives messages.
var ErrConsumerStopped = errors.New("rabbitmq: a consumer could not be recovered")

// RabbitMQ represents the functions to connect, publish and subscribe in RabbitMQ
type RabbitMQ interface {
	Close()
	Ping() error
	Publish(ctx context.Context, exchange, routingKey string, msg Publishing) error
	Subscribe(cg ConsumerConfig, subHandler SubscribeHandler) error
	DeclareQueue(cg ConsumerConfig) error
}

// Default reconnection parameters, applied when the client is created without WithReconnection.
const (
	DefaultReconnectMaxRetries = amqp.DefaultMaxRetryCount
	DefaultReconnectInterval   = amqp.DefaultRetryInterval
)

// ReconnectForever, given to WithReconnection as maxRetries, keeps retrying until the broker is back.
// Use it for long-running consumers that must outlive a broker outage of any length.
const ReconnectForever = math.MaxInt

// Option configures the client created by New.
type Option func(*options)

type options struct {
	recovery      *amqp.Recovery
	reconnectWhen func() bool
	middlewares   []Middleware
}

func defaultOptions() *options {
	return &options{
		recovery: &amqp.Recovery{
			ReconnectionConfig: &amqp.ReconnectionConfig{
				MaxRetryCount: DefaultReconnectMaxRetries,
				RetryInterval: DefaultReconnectInterval,
			},
		},
	}
}

// WithReconnection sets how many times, and how often, the client tries to reconnect
// after the connection to the broker is lost. Exchanges, queues, bindings and consumers
// registered through Subscribe are re-declared automatically after a successful reconnection.
// maxRetries must be greater than zero, otherwise reconnection is disabled; ReconnectForever
// never gives up.
func WithReconnection(maxRetries int, interval time.Duration) Option {
	return func(o *options) {
		if maxRetries <= 0 {
			o.recovery = nil
			return
		}
		o.recovery = &amqp.Recovery{
			ReconnectionConfig: &amqp.ReconnectionConfig{
				MaxRetryCount: maxRetries,
				RetryInterval: interval,
			},
		}
	}
}

// WithReconnectionWhen makes the reconnection conditional: enabled is called every time the
// connection (or one of its channels) is lost, and the client only tries to reconnect when it
// returns true. Use it to turn the reconnection on and off at runtime, for example from a
// feature toggle, without restarting the service.
//
// When enabled returns false the client stays closed for good, as with WithoutReconnection:
// Ping returns an error, consumers stop and a later true is not noticed. The number of attempts
// and the interval still come from WithReconnection (or the defaults), and the option has no
// effect together with WithoutReconnection.
func WithReconnectionWhen(enabled func() bool) Option {
	return func(o *options) {
		o.reconnectWhen = enabled
	}
}

// conditionalRecovery asks enabled, at the moment the connection or a channel is lost,
// whether the recovery given by next should run.
type conditionalRecovery struct {
	enabled func() bool
	next    amqp.ConnectionRecovery
	// channelLeftClosed, when set, is told of every channel that is not recovered.
	channelLeftClosed func(ch *amqp.Channel)
}

func (r *conditionalRecovery) OnConnectionClose(conn *amqp.Connection, err *amqp.Error) {
	if r.enabled() {
		r.next.OnConnectionClose(conn, err)
		return
	}

	logger.NoCTX().Warnw("RabbitMQ reconnection is disabled, the connection stays closed")
	if conn != nil {
		// The connection is already closed, so this only records the intent to
		// close, which keeps anything else from reconnecting it later.
		_ = conn.Close()
	}
}

func (r *conditionalRecovery) OnChannelClose(ch *amqp.Channel, err *amqp.Error) {
	if r.enabled() {
		r.next.OnChannelClose(ch, err)
		return
	}

	logger.NoCTX().Warnw("RabbitMQ reconnection is disabled, the channel stays closed")
	if r.channelLeftClosed != nil {
		r.channelLeftClosed(ch)
	}
}

// session is one consumer on one channel, from the registration until that channel is lost.
// A consumer never outlives its channel: after a loss it is registered again on a new channel,
// as a new session, so the deliveries and the delivery tags of two sessions never mix.
//
// It is the Acknowledger of the deliveries handed to the handler, and refuses to settle them
// once the session has ended.
type session struct {
	ch    *amqp.Channel
	acker amqp.Acknowledger
	ended atomic.Bool
	// stopped is set when the channel was left closed because the reconnection was disabled.
	stopped atomic.Bool
}

func (s *session) Ack(tag uint64, multiple bool) error {
	if s.ended.Load() {
		return ErrStaleDelivery
	}
	return s.acker.Ack(tag, multiple)
}

func (s *session) Nack(tag uint64, multiple, requeue bool) error {
	if s.ended.Load() {
		return ErrStaleDelivery
	}
	return s.acker.Nack(tag, multiple, requeue)
}

func (s *session) Reject(tag uint64, requeue bool) error {
	if s.ended.Load() {
		return ErrStaleDelivery
	}
	return s.acker.Reject(tag, requeue)
}

// sessionRecovery keeps the driver from recovering a consumer on the channel it was using.
// The driver reopens the same channel object and feeds the same delivery channel, so a delivery
// received before the loss could be settled after it, with a tag that by then names another
// message.
//
// The sessions are ended as soon as the loss is reported, which is before the driver reopens
// anything. Once the channels are open again the ones that had a consumer are closed instead of
// re-subscribed, which ends their consume loops and makes the client subscribe on new channels.
type sessionRecovery struct {
	client   *Client
	next     amqp.ConnectionRecovery
	topology amqp.TopologyRecovery
}

func (r *sessionRecovery) OnConnectionClose(conn *amqp.Connection, err *amqp.Error) {
	r.client.endSessions()
	r.next.OnConnectionClose(conn, err)
}

func (r *sessionRecovery) OnChannelClose(ch *amqp.Channel, err *amqp.Error) {
	r.client.endSession(ch)
	r.next.OnChannelClose(ch, err)
}

func (r *sessionRecovery) RecoverTopology(conn *amqp.Connection, channels []*amqp.Channel) ([]amqp.TopologyRecoveryEntity, error) {
	var consumers, others []*amqp.Channel
	for _, ch := range channels {
		if r.client.hasSession(ch) {
			consumers = append(consumers, ch)
		} else {
			others = append(others, ch)
		}
	}

	var skipped []amqp.TopologyRecoveryEntity
	if len(others) > 0 {
		var err error
		skipped, err = r.topology.RecoverTopology(conn, others)
		if err != nil {
			// The driver drops the connection and tries again, with the same channels.
			return skipped, err
		}
	}

	for _, ch := range consumers {
		r.client.discardSession(ch)
	}
	return skipped, nil
}

// connState follows the connection lifecycle reported by the driver, so that a consumer is only
// registered again once the connection is usable.
type connState struct {
	mu           sync.Mutex
	cond         *sync.Cond
	reconnecting bool
	closed       bool
}

func newConnState() *connState {
	s := &connState{}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *connState) watch(states <-chan *amqp.StateChanged) {
	for sc := range states {
		s.set(sc.To)
	}
	s.set(amqp.StateClosed)
}

func (s *connState) set(to amqp.LifeCycleState) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch to {
	case amqp.StateReconnecting:
		s.reconnecting = true
	case amqp.StateOpen:
		s.reconnecting = false
	case amqp.StateClosed:
		s.closed = true
	}
	s.cond.Broadcast()
}

// awaitOpen blocks while the connection is reconnecting and reports whether it can be used.
// It returns false when the connection is closed for good.
func (s *connState) awaitOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for s.reconnecting && !s.closed {
		s.cond.Wait()
	}
	return !s.closed
}

// WithMiddlewares registers middlewares applied to every consumer created by Subscribe.
// They run before the middlewares given in ConsumerConfig.Middlewares.
func WithMiddlewares(mws ...Middleware) Option {
	return func(o *options) {
		o.middlewares = append(o.middlewares, mws...)
	}
}

// WithoutReconnection disables automatic reconnection. When the connection is lost,
// Ping returns an error and consumers stop receiving messages until a new client is created.
func WithoutReconnection() Option {
	return func(o *options) {
		o.recovery = nil
	}
}

// Client represents the client with connection to RabbitMQ.
type Client struct {
	conn        *amqp.Connection
	middlewares []Middleware

	mu        sync.Mutex
	publishCh *amqp.Channel

	// reconnect is nil when the reconnection is disabled. The fields below are only used with it.
	reconnect *amqp.ReconnectionConfig
	state     *connState
	closing   atomic.Bool
	// stoppedConsumers counts the consumers that are not receiving messages, see ErrConsumerStopped.
	stoppedConsumers atomic.Int32

	sessionsMu sync.Mutex
	sessions   map[*amqp.Channel]*session
}

func (c *Client) addSession(s *session) {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	if c.sessions == nil {
		c.sessions = make(map[*amqp.Channel]*session)
	}
	c.sessions[s.ch] = s
}

func (c *Client) hasSession(ch *amqp.Channel) bool {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	_, ok := c.sessions[ch]
	return ok
}

// endSession ends the session of ch, if it has one. The session stays registered until its
// channel is closed by discardSession.
func (c *Client) endSession(ch *amqp.Channel) {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	if s, ok := c.sessions[ch]; ok {
		s.ended.Store(true)
	}
}

func (c *Client) endSessions() {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	for _, s := range c.sessions {
		s.ended.Store(true)
	}
}

// stopSession records that the consumer of ch, if it has one, stopped because its channel was
// left closed. It is undone by discardSession if the channel is reopened by a later recovery of
// the connection, since the consumer is then registered again.
func (c *Client) stopSession(ch *amqp.Channel) {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	s, ok := c.sessions[ch]
	if !ok {
		return
	}
	s.ended.Store(true)
	if s.stopped.CompareAndSwap(false, true) {
		c.stoppedConsumers.Add(1)
		logger.NoCTX().Errorw("RabbitMQ consumer stopped, its channel was lost while the reconnection is disabled")
	}
}

// discardSession ends the session of ch and closes the channel, which closes the delivery
// channel of its consumer.
//
// The channel must be open: closing a channel that the driver still has to reopen would make
// every later recovery of the connection fail on it. A closed one is left registered, and is
// discarded after the driver reopens it.
func (c *Client) discardSession(ch *amqp.Channel) {
	c.endSession(ch)
	if ch.IsClosed() {
		return
	}

	c.sessionsMu.Lock()
	if s, ok := c.sessions[ch]; ok && s.stopped.CompareAndSwap(true, false) {
		c.stoppedConsumers.Add(-1)
	}
	delete(c.sessions, ch)
	c.sessionsMu.Unlock()

	if err := ch.Close(); err != nil {
		logger.NoCTX().Warnw("RabbitMQ failed to close the channel of a lost consumer", "error", err.Error())
	}
}

// New Connect and returns the AMQP Client that implements the AMQP interface.
// Automatic reconnection is enabled by default, see WithReconnection and WithoutReconnection.
func New(amqpURI, projectName string, opts ...Option) (RabbitMQ, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	c := &Client{middlewares: o.middlewares}
	if o.recovery != nil {
		var next amqp.ConnectionRecovery = &amqp.DefaultConnectionRecovery{}
		if o.reconnectWhen != nil {
			next = &conditionalRecovery{enabled: o.reconnectWhen, next: next, channelLeftClosed: c.stopSession}
		}
		hooks := &sessionRecovery{client: c, next: next, topology: &amqp.DefaultTopologyRecovery{}}
		o.recovery.ConnectionRecovery = hooks
		o.recovery.TopologyRecovery = hooks

		c.reconnect = o.recovery.ReconnectionConfig
		c.state = newConnState()
	}

	var err error
	cfg := amqp.Config{
		Properties: amqp.Table{
			"connection_name": projectName,
		},
		Recovery: o.recovery,
	}
	c.conn, err = amqp.DialConfig(amqpURI, cfg)
	if err != nil {
		return c, err
	}

	if o.recovery != nil {
		states := make(chan *amqp.StateChanged, 8)
		c.conn.NotifyStateChange(states)
		go logStateChanges(projectName, states)

		lifecycle := make(chan *amqp.StateChanged, 8)
		c.conn.NotifyStateChange(lifecycle)
		go c.state.watch(lifecycle)
	}
	return c, nil
}

// DefaultHandlerTimeout is the timeout of the context given to the handler when ConsumerConfig.HandlerTimeout is zero.
const DefaultHandlerTimeout = 10 * time.Second

// ConsumerConfig represents all configs to create and configure a subscribe/consumer.
// Only the five name fields are required; the zero value of every other field keeps the
// default behaviour (durable exchange and queue, auto-ack, 10s handler timeout).
type ConsumerConfig struct {
	ExchangeName string
	ExchangeType string // fanout, topic, direct
	QueueName    string
	BindingKey   string
	ConsumerName string

	Exchange ExchangeOptions
	Queue    QueueOptions
	Consume  ConsumeOptions

	// Middlewares wrap the handler of this consumer, after the client-level ones from WithMiddlewares.
	Middlewares []Middleware

	// HandlerTimeout bounds the context given to the handler. Zero means DefaultHandlerTimeout,
	// a negative value disables the timeout.
	HandlerTimeout time.Duration
}

// ExchangeOptions are the optional flags of the exchange declaration.
type ExchangeOptions struct {
	// Durable survives a broker restart. Defaults to true, use NotDurable to set it to false.
	Durable    *bool
	AutoDelete bool
	Internal   bool
	NoWait     bool
	Args       Table
}

// QueueOptions are the optional flags of the queue declaration.
type QueueOptions struct {
	// Durable survives a broker restart. Defaults to true, use NotDurable to set it to false.
	Durable    *bool
	AutoDelete bool
	Exclusive  bool
	NoWait     bool
	Args       Table
}

// NotDurable is a ready-made value for ExchangeOptions.Durable and QueueOptions.Durable.
var NotDurable = boolPtr(false)

func boolPtr(b bool) *bool { return &b }

// durable resolves the Durable pointer, defaulting to true when it is nil.
func durable(v *bool) bool {
	return v == nil || *v
}

// ConsumeOptions are the optional flags of the consumer registration.
type ConsumeOptions struct {
	// ManualAck disables auto-ack. The message is then acked when the handler returns nil,
	// nacked with requeue when it returns an error wrapping ErrRequeue (see Requeue),
	// and nacked without requeue (dead-lettered or dropped) on any other error.
	ManualAck bool
	// PrefetchCount limits the unacknowledged messages in flight for this consumer (basic.qos).
	// Zero leaves the broker default (unlimited). Only meaningful with ManualAck.
	PrefetchCount int
	Exclusive     bool
	NoLocal       bool
	NoWait        bool
	Args          Table
}

// Subscribe subscribe in a queue in exchange to consume events that is published in her.
// Open a new channel in the client connection.
// Passing the parameters of name of exchange, type of exchange (direct, topic or fanout), queue name, binding key.
// And a handler function to execute in consume, where stay the business logic for execute when the event is received.
func (c *Client) Subscribe(cg ConsumerConfig, subHandler SubscribeHandler) error {
	if c.conn == nil {
		return amqp.ErrClosed
	}

	s, msgs, err := c.openSession(cg)
	if err != nil {
		return err
	}

	logger.NoCTX().Infow("RabbitMQ consumer registered",
		"exchange", cg.ExchangeName,
		"queue", cg.QueueName,
		"routing_key", cg.BindingKey,
		"consumer_name", cg.ConsumerName,
	)

	go c.consume(cg, consumer{
		handler:   chain(subHandler, c.middlewares, cg.Middlewares),
		manualAck: cg.Consume.ManualAck,
		timeout:   cg.HandlerTimeout,
		queue:     cg.QueueName,
		session:   s,
	}, msgs)
	return nil
}

// openSession opens a channel, declares the topology of cg on it and registers the consumer.
func (c *Client) openSession(cg ConsumerConfig) (*session, <-chan amqp.Delivery, error) {
	ch, err := c.conn.Channel()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to open a channel: %s", err)
	}

	s := &session{ch: ch, acker: ch}
	if c.reconnect != nil {
		// Registered before anything is declared, so a channel that the broker closes for a
		// failed declaration is discarded after the driver reopens it.
		c.addSession(s)
	}

	msgs, err := subscribe(ch, cg)
	if err != nil {
		if c.reconnect != nil {
			c.discardSession(ch)
		}
		return nil, nil, err
	}
	return s, msgs, nil
}

// subscribe declares the topology of cg on ch and registers the consumer.
func subscribe(ch *amqp.Channel, cg ConsumerConfig) (<-chan amqp.Delivery, error) {
	queue, err := declareTopology(ch, cg)
	if err != nil {
		return nil, err
	}

	if cg.Consume.PrefetchCount > 0 {
		if err := ch.Qos(cg.Consume.PrefetchCount, 0, false); err != nil {
			return nil, fmt.Errorf("Failed to set prefetch count: %s", err)
		}
	}

	msgs, err := ch.Consume(
		queue.Name,            // queue
		cg.ConsumerName,       // tag
		!cg.Consume.ManualAck, // auto-ack
		cg.Consume.Exclusive,  // exclusive
		cg.Consume.NoLocal,    // no-local
		cg.Consume.NoWait,     // no-wait
		cg.Consume.Args,       // args
	)
	if err != nil {
		return nil, fmt.Errorf("Failed to register a consumer: %s", err)
	}
	return msgs, nil
}

// consume runs the consumer until it can no longer be recovered. Each time its channel is lost
// the consume loop ends, and the consumer is registered again on a new channel.
func (c *Client) consume(cg ConsumerConfig, cons consumer, msgs <-chan amqp.Delivery) {
	for {
		consumeLoop(msgs, cons)

		if c.reconnect == nil {
			return
		}
		cons.session, msgs = c.resubscribe(cg)
		if cons.session == nil {
			return
		}
	}
}

// resubscribe registers the consumer of cg again, on a new channel. A failure is retried with
// the parameters of WithReconnection; a failure caused by the connection being down is not
// counted, since the connection has its own recovery. It returns a nil session when the client
// is closed or the attempts are exhausted.
func (c *Client) resubscribe(cg ConsumerConfig) (*session, <-chan amqp.Delivery) {
	fields := []any{
		"exchange", cg.ExchangeName,
		"queue", cg.QueueName,
		"routing_key", cg.BindingKey,
		"consumer_name", cg.ConsumerName,
	}

	for failures := 0; failures < c.reconnect.MaxRetryCount; {
		if c.closing.Load() || !c.state.awaitOpen() || c.closing.Load() {
			return nil, nil
		}

		s, msgs, err := c.openSession(cg)
		if err == nil {
			logger.NoCTX().Infow("RabbitMQ consumer recovered", fields...)
			return s, msgs
		}
		if !c.conn.IsClosed() {
			failures++
		}
		logger.NoCTX().Warnw("RabbitMQ failed to recover consumer", append(fields, "error", err.Error())...)

		// Same pause as the driver takes between its reconnection attempts.
		time.Sleep(c.reconnect.RetryInterval + time.Duration(rand.Intn(500))*time.Millisecond)
	}

	c.stoppedConsumers.Add(1)
	logger.NoCTX().Errorw("RabbitMQ consumer stopped, it could not be recovered", fields...)
	return nil, nil
}

// DeclareQueue declares the exchange and the queue of cg and binds them, without consuming.
// Use it for queues that no service consumes, such as a retry queue that holds messages for
// "x-message-ttl" and then dead-letters them back to the main exchange.
//
// Only the topology fields of cg are used (ExchangeName, ExchangeType, QueueName, BindingKey,
// Exchange and Queue); ConsumerName, Consume, Middlewares and HandlerTimeout are ignored.
// The declaration runs on a channel that is closed before returning. Prefer durable queues
// (the default): the re-declaration of a transient one after a reconnection is not guaranteed.
func (c *Client) DeclareQueue(cg ConsumerConfig) error {
	if c.conn == nil {
		return amqp.ErrClosed
	}

	ch, err := c.conn.Channel()
	if err != nil {
		return fmt.Errorf("Failed to open a channel: %s", err)
	}
	// The declaration error is the one worth returning. After a failed declare the broker has
	// already closed the channel, so Close would only report that again.
	defer func() { _ = ch.Close() }()

	if _, err := declareTopology(ch, cg); err != nil {
		return err
	}

	logger.NoCTX().Infow("RabbitMQ queue declared",
		"exchange", cg.ExchangeName,
		"queue", cg.QueueName,
		"routing_key", cg.BindingKey,
	)
	return nil
}

// declareTopology declares the exchange and the queue of cg on ch and binds them.
func declareTopology(ch *amqp.Channel, cg ConsumerConfig) (amqp.Queue, error) {
	err := ch.ExchangeDeclare(
		cg.ExchangeName,              // name of the exchange
		cg.ExchangeType,              // type
		durable(cg.Exchange.Durable), // durable
		cg.Exchange.AutoDelete,       // delete when complete
		cg.Exchange.Internal,         // internal
		cg.Exchange.NoWait,           // noWait
		cg.Exchange.Args,             // arguments
	)
	if err != nil {
		return amqp.Queue{}, fmt.Errorf("Failed to register an Exchange: %s", err)
	}

	queue, err := ch.QueueDeclare(
		cg.QueueName,              // name of the queue
		durable(cg.Queue.Durable), // durable
		cg.Queue.AutoDelete,       // delete when usused
		cg.Queue.Exclusive,        // exclusive
		cg.Queue.NoWait,           // noWait
		cg.Queue.Args,             // arguments
	)
	if err != nil {
		return amqp.Queue{}, fmt.Errorf("Failed to register an Queue: %s", err)
	}

	err = ch.QueueBind(
		queue.Name,      // name of the queue
		cg.BindingKey,   // bindingKey
		cg.ExchangeName, // sourceExchange
		false,           // noWait
		nil,             // arguments
	)
	if err != nil {
		return amqp.Queue{}, fmt.Errorf("Queue Bind: %s", err)
	}

	return queue, nil
}

// chain wraps handler with the client-level and then the consumer-level middlewares,
// so the first middleware of the client is the outermost one.
func chain(handler SubscribeHandler, groups ...[]Middleware) SubscribeHandler {
	var all []Middleware
	for _, g := range groups {
		all = append(all, g...)
	}
	for i := len(all) - 1; i >= 0; i-- {
		handler = all[i](handler)
	}
	return handler
}

// Publish publishes a message to the exchange with the given routing key.
// The exchange must already exist (for example declared by a Subscribe on the same or another service).
// All publishes share one channel that is opened lazily and reopened when it is found closed.
// While the client is reconnecting the publish fails with amqp091.ErrClosed, callers should retry.
//
// A producer span is created from ctx and its trace context is injected into the message headers
// (traceparent, tracestate, baggage), so the consumer continues the same trace. Without an
// OpenTelemetry tracer provider no span is created; whether anything is injected depends on the
// global propagator and on the trace context carried by ctx, so an incoming trace is still
// forwarded when tracing is disabled but a propagator is installed.
func (c *Client) Publish(ctx context.Context, exchange, routingKey string, msg Publishing) (err error) {
	ctx, span := startPublishSpan(ctx, exchange, routingKey, &msg)
	defer func() { endSpan(span, err) }()

	ch, err := c.publishChannel()
	if err != nil {
		return fmt.Errorf("Failed to open a publish channel: %w", err)
	}

	err = ch.PublishWithContext(
		ctx,
		exchange,   // exchange
		routingKey, // routing key
		false,      // mandatory
		false,      // immediate
		msg,
	)
	if err != nil {
		return fmt.Errorf("Failed to publish message to exchange %s with routing key %s: %w", exchange, routingKey, err)
	}
	return nil
}

func (c *Client) publishChannel() (*amqp.Channel, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil || c.conn.IsClosed() {
		return nil, amqp.ErrClosed
	}
	if c.publishCh != nil && !c.publishCh.IsClosed() {
		return c.publishCh, nil
	}

	ch, err := c.conn.Channel()
	if err != nil {
		return nil, err
	}
	c.publishCh = ch
	return ch, nil
}

// Close will close the publish channel and the connection.
func (c *Client) Close() {
	c.closing.Store(true)

	c.mu.Lock()
	if c.publishCh != nil {
		c.publishCh.Close()
		c.publishCh = nil
	}
	c.mu.Unlock()

	if c.conn != nil {
		c.conn.Close()
	}
}

// Ping get the status of connection with RabbitMQ.
// It also fails with ErrConsumerStopped when the connection is open but a consumer stopped.
func (c *Client) Ping() error {
	if c.conn == nil || c.conn.IsClosed() {
		return amqp.ErrClosed
	}
	if c.stoppedConsumers.Load() > 0 {
		return ErrConsumerStopped
	}
	return nil
}

type consumer struct {
	handler   SubscribeHandler
	manualAck bool
	timeout   time.Duration
	queue     string
	// session settles the deliveries of the loop. Nil leaves the Acknowledger they came with.
	session *session
}

func consumeLoop(deliveries <-chan amqp.Delivery, c consumer) {
	discarded := 0
	for d := range deliveries {
		if c.session != nil {
			// A delivery still buffered when its channel was lost is back in the queue and will
			// be delivered again, so handling it here would only duplicate the work. With
			// auto-ack the broker has already dropped it, and this is the only copy.
			if c.manualAck && c.session.ended.Load() {
				discarded++
				continue
			}
			d.Acknowledger = c.session
		}
		handleDelivery(d, c)
	}

	if discarded > 0 {
		logger.NoCTX().Warnw("RabbitMQ discarded deliveries of a lost channel, the broker delivers them again",
			"queue", c.queue,
			"count", discarded,
		)
	}
}

func handleDelivery(d amqp.Delivery, c consumer) {
	// The consumer span continues the trace propagated in the message headers by Publish.
	ctx, span := startConsumeSpan(context.Background(), c.queue, d)
	switch {
	case c.timeout == 0:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultHandlerTimeout)
		defer cancel()
	case c.timeout > 0:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	// The span is ended by a deferred closure registered before the handler runs, so it is also
	// closed when the handler panics. The closure reads err after the handler assigns it. A panic
	// is recorded on the span as an error and then re-raised, so the process still crashes as before.
	var err error
	defer func() {
		if r := recover(); r != nil {
			endSpan(span, fmt.Errorf("handler panic: %v", r))
			panic(r)
		}
		endSpan(span, err)
	}()

	// Invoke the handlerFunc func we passed as parameter.
	err = c.handler(ctx, &Message{
		Delivery: d,
		Body:     d.Body,
	})
	if errors.Is(err, ErrDeferAck) {
		// The handler owns the delivery from here on and acks or nacks it later.
		// It is not a failure, so the span must not record it.
		err = nil
		return
	}
	if !c.manualAck {
		return
	}

	fields := []any{
		"queue", c.queue,
		"routing_key", d.RoutingKey,
		"delivery_tag", d.DeliveryTag,
	}

	switch {
	case err == nil:
		if ackErr := d.Ack(false); ackErr != nil {
			logSettleFailure("RabbitMQ ack failed", ackErr, fields)
		}
	case errors.Is(err, ErrRequeue):
		logger.NoCTX().Warnw("RabbitMQ message requeued", append(fields, "error", err.Error())...)
		if nackErr := d.Nack(false, true); nackErr != nil {
			logSettleFailure("RabbitMQ requeue failed", nackErr, fields)
		}
	default:
		logger.NoCTX().Warnw("RabbitMQ message rejected", append(fields, "error", err.Error())...)
		if nackErr := d.Nack(false, false); nackErr != nil {
			logSettleFailure("RabbitMQ reject failed", nackErr, fields)
		}
	}
}

// logSettleFailure logs an ack or nack that failed. A stale delivery (ErrStaleDelivery) is the
// expected outcome for the message in flight when its channel was lost: the broker delivers it
// again, so it is a warning. Any other failure is an error.
func logSettleFailure(msg string, err error, fields []any) {
	fields = append(fields, "error", err.Error())
	if errors.Is(err, ErrStaleDelivery) {
		logger.NoCTX().Warnw(msg+", the broker delivers the message again", fields...)
		return
	}
	logger.NoCTX().Errorw(msg, fields...)
}

// logStateChanges logs the connection lifecycle (reconnecting, recovered, closed) reported by the driver.
func logStateChanges(projectName string, states <-chan *amqp.StateChanged) {
	for s := range states {
		switch {
		case s.To == amqp.StateReconnecting:
			logger.NoCTX().Warnw("RabbitMQ connection lost, reconnecting", "connection", projectName)
		case s.From == amqp.StateReconnecting && s.To == amqp.StateOpen:
			logger.NoCTX().Infow("RabbitMQ connection recovered", "connection", projectName)
			for _, e := range s.SkippedTopologyEntities {
				logger.NoCTX().Errorw("RabbitMQ connection could not recover topology entity",
					"connection", projectName,
					"entity_type", e.EntityType.String(),
					"entity_name", e.EntityName,
					"error", e.Err.Error(),
				)
			}
		case s.To == amqp.StateClosed && s.Err != nil:
			logger.NoCTX().Errorw("RabbitMQ connection closed", "connection", projectName, "error", s.Err.Error())
		}
	}
}
