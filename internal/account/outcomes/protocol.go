// Package outcomes is opt-in outcome reporting (`friday outcomes on|off|status|preview`): the
// archymedes.outcome/v1 contract, the allow-list builder that turns a finished task into one event,
// consent, the local queue, and batched delivery. It is the Go port of the TypeScript engine's
// platform/outcome-protocol.ts, platform/outcomes.ts, platform/outcome-reporting.ts and
// commands/outcomes.ts; both engines read and write the same outcomes.json and outcomes-queue.jsonl.
package outcomes

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

// The contract's names and bounds (packages/friday-cli/src/platform/outcome-protocol.ts, itself
// vendored from the receiving service's validator).
const (
	Schema           = "archymedes.outcome/v1"
	MaxBatchEvents   = 100
	MaxBatchBytes    = 64 * 1024
	MaxFeatureKeys   = 64
	maxFutureSkewMs  = 24 * 60 * 60 * 1000
	productForFriday = "friday"
)

var productKinds = map[string]string{"friday": "task", "orion": "decision", "argus": "finding"}

var (
	enumPattern = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)
	uuidV4      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	isoUTC      = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d{1,9})?Z$`)
	appVersion  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)
	digitRun    = regexp.MustCompile(`\d{7,}`)
	uuidShape   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	hexRun      = regexp.MustCompile(`[0-9a-f]{16,}`)
	hostLike    = regexp.MustCompile(`(^|[._:-])www\.|\.(com|org|net|edu|gov|io|dev|app|ai|co|me|info|biz|xyz|us|uk|rw|ng|ke|za|de|fr)$`)
)

var eventKeys = map[string]bool{"schema": true, "id": true, "product": true, "kind": true, "occurredAt": true, "installId": true, "appVersion": true, "consent": true, "features": true, "prediction": true, "outcome": true}

// IsEnum is whether value is a safe enum token: in the enum alphabet and not shaped like an
// identifier (a long digit run, a UUID, a hash, a host name).
func IsEnum(value string) bool {
	if !enumPattern.MatchString(value) || digitRun.MatchString(value) || uuidShape.MatchString(value) || hostLike.MatchString(value) {
		return false
	}
	for _, run := range hexRun.FindAllString(value, -1) {
		if strings.ContainsAny(run, "0123456789") && strings.ContainsAny(run, "abcdef") {
			return false
		}
	}
	return true
}

func isEnumValue(value any) bool {
	s, ok := value.(string)
	return ok && IsEnum(s)
}

func isUUIDv4(value any) bool {
	s, ok := value.(string)
	return ok && uuidV4.MatchString(s)
}

func finite(value any) (float64, bool) {
	f, ok := value.(float64)
	return f, ok && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// isoMillis is the instant an ISO-8601 UTC timestamp names, false when it is not one.
func isoMillis(value any) (int64, bool) {
	s, ok := value.(string)
	if !ok || !isoUTC.MatchString(s) {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// ValidateOptions bound a validation: with Now set, events dated more than a day after it are refused.
type ValidateOptions struct{ Now time.Time }

// validate is the receiving service's validator: every contract violation, none when the event is valid.
func validate(input any, options ValidateOptions) []string {
	event, ok := input.(*jsjson.Object)
	if !ok || event == nil {
		return []string{"event: must be an object"}
	}
	var errs []string
	fail := func(path, message string) { errs = append(errs, path+": "+message) }
	get := func(key string) any { v, _ := event.Get(key); return v }
	has := func(o *jsjson.Object, key string) bool { _, ok := o.Get(key); return ok }
	checkKeys := func(o *jsjson.Object, allowed []string, path string) {
		for _, key := range o.Keys() {
			known := false
			for _, a := range allowed {
				known = known || a == key
			}
			if !known {
				fail(path+"."+key, "unknown field")
			}
		}
	}

	for _, key := range event.Keys() {
		if !eventKeys[key] {
			fail(key, "unknown field")
		}
	}
	if get("schema") != Schema {
		fail("schema", fmt.Sprintf("must be %q", Schema))
	}
	if !isUUIDv4(get("id")) {
		fail("id", "must be a lower-case UUID v4")
	}
	if !isUUIDv4(get("installId")) {
		fail("installId", "must be a lower-case UUID v4")
	}
	product, _ := get("product").(string)
	if kind, known := productKinds[product]; !known {
		fail("product", "must be friday, orion or argus")
	} else if get("kind") != kind {
		fail("kind", fmt.Sprintf("must be %q for %s", kind, product))
	}
	if occurred, ok := isoMillis(get("occurredAt")); !ok {
		fail("occurredAt", "must be an ISO-8601 UTC timestamp")
	} else if !options.Now.IsZero() && occurred-options.Now.UnixMilli() > maxFutureSkewMs {
		fail("occurredAt", "is too far in the future")
	}
	if version, ok := get("appVersion").(string); !ok || !appVersion.MatchString(version) {
		fail("appVersion", "must be a version token")
	}

	if consent, ok := get("consent").(*jsjson.Object); !ok {
		fail("consent", "must be an object")
	} else {
		checkKeys(consent, []string{"scope", "grantedAt"}, "consent")
		if scope, _ := consent.Get("scope"); scope != "outcomes" {
			fail("consent.scope", `must be "outcomes"`)
		}
		granted, _ := consent.Get("grantedAt")
		if _, ok := isoMillis(granted); !ok {
			fail("consent.grantedAt", "must be an ISO-8601 UTC timestamp")
		}
	}

	if features, ok := get("features").(*jsjson.Object); !ok {
		fail("features", "must be an object")
	} else {
		keys := features.Keys()
		if len(keys) > MaxFeatureKeys {
			fail("features", fmt.Sprintf("must have at most %d keys", MaxFeatureKeys))
		}
		for _, key := range keys {
			if !IsEnum(key) {
				fail("features", "keys must be enum tokens")
				continue
			}
			value, _ := features.Get(key)
			_, isBool := value.(bool)
			_, isNumber := finite(value)
			if !isBool && !isNumber && !isEnumValue(value) {
				fail("features."+key, "must be a finite number, boolean, or enum token")
			}
		}
	}

	if has(event, "prediction") {
		if prediction, ok := get("prediction").(*jsjson.Object); !ok {
			fail("prediction", "must be an object")
		} else {
			checkKeys(prediction, []string{"label", "p"}, "prediction")
			if label, _ := prediction.Get("label"); !isEnumValue(label) {
				fail("prediction.label", "must be an enum token")
			}
			if p, present := prediction.Get("p"); present {
				if f, ok := finite(p); !ok || f < 0 || f > 1 {
					fail("prediction.p", "must be a number in [0, 1]")
				}
			}
		}
	}

	if outcome, ok := get("outcome").(*jsjson.Object); !ok {
		fail("outcome", "is required and must be an object")
	} else {
		checkKeys(outcome, []string{"label", "value"}, "outcome")
		if label, _ := outcome.Get("label"); !isEnumValue(label) {
			fail("outcome.label", "must be an enum token")
		}
		if value, present := outcome.Get("value"); present {
			if _, ok := finite(value); !ok {
				fail("outcome.value", "must be a finite number")
			}
		}
	}
	return errs
}

// Event is one archymedes.outcome/v1 event, held as the JSON object it is on the wire so that what
// is queued, previewed and sent is one spelling.
type Event struct{ object *jsjson.Object }

// Object is the event's JSON object.
func (e Event) Object() *jsjson.Object { return e.object }

// JSON is the event as one compact line, as it is queued and sent.
func (e Event) JSON() string { return jsjson.Stringify(e.object, "") }

// MarshalJSON is JSON.
func (e Event) MarshalJSON() ([]byte, error) { return []byte(e.JSON()), nil }

func (e Event) text(key string) string { s, _ := e.object.String(key); return s }

// ID is the event's idempotency key.
func (e Event) ID() string { return e.text("id") }

// InstallID is the install the event is reported under.
func (e Event) InstallID() string { return e.text("installId") }

// Features are the event's descriptors.
func (e Event) Features() *jsjson.Object {
	v, _ := e.object.Get("features")
	o, _ := v.(*jsjson.Object)
	return o
}

// Feature is one descriptor: a string, float64 or bool.
func (e Event) Feature(key string) (any, bool) { return e.Features().Get(key) }

// Validate lists the event's contract violations; none when it is valid.
func (e Event) Validate() []string { return validate(e.object, ValidateOptions{}) }

// ParseEvent reads one event from JSON text and refuses one the service would refuse.
func ParseEvent(text string) (Event, []string) {
	value, err := jsjson.Parse(text)
	if err != nil {
		return Event{}, []string{"event: is not JSON"}
	}
	if errs := validate(value, ValidateOptions{}); len(errs) > 0 {
		return Event{}, errs
	}
	return Event{object: value.(*jsjson.Object)}, nil
}

// Batch is one request body: {"events":[…]}.
type Batch struct{ Events []Event }

func (b Batch) object() *jsjson.Object {
	list := make([]any, len(b.Events))
	for i, e := range b.Events {
		list[i] = e.object
	}
	return jsjson.NewObject("events", list)
}

// JSON is the body exactly as it is sent.
func (b Batch) JSON() string { return jsjson.Stringify(b.object(), "") }

// Pretty is the body as `friday outcomes preview` prints it: the same value, indented.
func (b Batch) Pretty() string { return jsjson.Stringify(b.object(), "  ") }

// ValidateBatch is the service's check of a request body: batch-level errors, then how many events
// are valid and which are not.
func ValidateBatch(body string) (errs []string, valid int, invalid []string) {
	value, err := jsjson.Parse(body)
	batch, ok := value.(*jsjson.Object)
	if err != nil || !ok {
		return []string{"batch: must be an object"}, 0, nil
	}
	for _, key := range batch.Keys() {
		if key != "events" {
			return []string{key + ": unknown field"}, 0, nil
		}
	}
	raw, _ := batch.Get("events")
	events, ok := raw.([]any)
	if !ok {
		return []string{"events: must be an array"}, 0, nil
	}
	if len(events) < 1 || len(events) > MaxBatchEvents {
		return []string{fmt.Sprintf("events: must contain 1..%d events", MaxBatchEvents)}, 0, nil
	}
	if len(body) > MaxBatchBytes {
		return []string{fmt.Sprintf("batch: must be at most %d bytes", MaxBatchBytes)}, 0, nil
	}
	for _, event := range events {
		if problems := validate(event, ValidateOptions{}); len(problems) > 0 {
			invalid = append(invalid, strings.Join(problems, "; "))
		} else {
			valid++
		}
	}
	return nil, valid, invalid
}
