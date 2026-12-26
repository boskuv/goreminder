package service

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	rrulelib "github.com/teambition/rrule-go"

	"github.com/boskuv/goreminder/internal/models"
	"github.com/boskuv/goreminder/pkg/googlecalendar"
)

const (
	OutboxKindExportUpsert = "export_upsert"
	OutboxKindExportDelete = "export_delete"

	maxOutboxAttempts = 8
	// MaxBindingSyncAttempts caps automatic import retries for status=error bindings.
	// Force sync still runs regardless; success resets the counter.
	MaxBindingSyncAttempts = 8
)

var outboxBackoffSteps = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
}

// OutboxBackoff returns the delay before the next retry for the given 1-based attempt count.
func OutboxBackoff(attempts int) time.Duration {
	if attempts <= 0 {
		return outboxBackoffSteps[0]
	}
	idx := attempts - 1
	if idx >= len(outboxBackoffSteps) {
		return outboxBackoffSteps[len(outboxBackoffSteps)-1]
	}
	return outboxBackoffSteps[idx]
}

// BindingSyncBackoff returns the delay before the next automatic import sync retry.
// Same schedule as OutboxBackoff (1m → 5m → 30m → 2h).
func BindingSyncBackoff(attempts int) time.Duration {
	return OutboxBackoff(attempts)
}

// EventStartTime extracts the start instant from a Google event.
func EventStartTime(ev googlecalendar.Event) (time.Time, error) {
	if ev.Start.DateTime != nil {
		return ev.Start.DateTime.UTC(), nil
	}
	if ev.Start.Date != "" {
		t, err := time.ParseInLocation("2006-01-02", ev.Start.Date, time.UTC)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse all-day start: %w", err)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("event has no start")
}

// EventEndTime extracts the end instant from a Google event.
func EventEndTime(ev googlecalendar.Event) *time.Time {
	if ev.End.DateTime != nil {
		t := ev.End.DateTime.UTC()
		return &t
	}
	if ev.End.Date != "" {
		t, err := time.ParseInLocation("2006-01-02", ev.End.Date, time.UTC)
		if err != nil {
			return nil
		}
		return &t
	}
	return nil
}

// EventDurationSeconds returns duration between start and end when both exist.
func EventDurationSeconds(ev googlecalendar.Event) *int {
	start, err := EventStartTime(ev)
	if err != nil {
		return nil
	}
	end := EventEndTime(ev)
	if end == nil {
		return nil
	}
	secs := int(end.Sub(start).Seconds())
	if secs < 0 {
		return nil
	}
	return &secs
}

// RecurrenceToRRule converts Google recurrence lines to a single RRULE string (without RRULE: prefix).
func RecurrenceToRRule(recurrence []string) *string {
	for _, line := range recurrence {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(upper, "RRULE:") {
			rule := strings.TrimSpace(line[len("RRULE:"):])
			if rule == "" {
				continue
			}
			return &rule
		}
	}
	return nil
}

// RRuleToRecurrence wraps an RRULE string for Google Calendar API.
func RRuleToRecurrence(rrule *string) []string {
	if rrule == nil || strings.TrimSpace(*rrule) == "" {
		return nil
	}
	rule := strings.TrimSpace(*rrule)
	if strings.HasPrefix(strings.ToUpper(rule), "RRULE:") {
		return []string{rule}
	}
	return []string{"RRULE:" + rule}
}

// TruncateRecurrenceKeepingPast bounds a series so instances that have already
// ended by now stay, and the in-progress instance plus every later one drop off.
// It does that by replacing COUNT/UNTIL with UNTIL at the last finished start.
// Other lines (EXDATE, RDATE) are kept.
//
// ok is false when the event is not recurring, the rule cannot be parsed, or
// no instance has finished yet — the caller should delete the whole event.
func TruncateRecurrenceKeepingPast(recurrence []string, seriesStart, seriesEnd, now time.Time, allDay bool) (truncated []string, ok bool) {
	ruleBody := RecurrenceToRRule(recurrence)
	if ruleBody == nil {
		return nil, false
	}
	opt, err := rrulelib.StrToROption(strings.TrimSpace(*ruleBody))
	if err != nil {
		return nil, false
	}
	seriesStart = seriesStart.UTC()
	now = now.UTC()
	if opt.Dtstart.IsZero() {
		opt.Dtstart = seriesStart
	}
	rule, err := rrulelib.NewRRule(*opt)
	if err != nil {
		return nil, false
	}

	duration := seriesEnd.UTC().Sub(seriesStart)
	if !seriesEnd.After(seriesStart) {
		duration = 0
	}
	// An instance is still current while it has not ended, so the last kept
	// start is the latest one at or before now-duration.
	last := rule.Before(now.Add(-duration), true)
	if last.IsZero() {
		return nil, false
	}

	bounded := setRRuleUntil(*ruleBody, last.UTC(), allDay)
	out := []string{"RRULE:" + bounded}
	for _, line := range recurrence {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(upper, "RRULE:") || strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	return out, true
}

// setRRuleUntil drops COUNT and any previous UNTIL, then appends UNTIL.
// COUNT and UNTIL cannot both be set. All-day series use a date UNTIL.
func setRRuleUntil(rule string, until time.Time, allDay bool) string {
	rule = strings.TrimSpace(rule)
	if strings.HasPrefix(strings.ToUpper(rule), "RRULE:") {
		rule = strings.TrimSpace(rule[len("RRULE:"):])
	}
	var kept []string
	for _, part := range strings.Split(rule, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		switch strings.ToUpper(key) {
		case "COUNT", "UNTIL":
			continue
		default:
			kept = append(kept, part)
		}
	}
	untilValue := until.UTC().Format("20060102T150405Z")
	if allDay {
		untilValue = until.UTC().Format("20060102")
	}
	kept = append(kept, "UNTIL="+untilValue)
	return strings.Join(kept, ";")
}

// CronExpressionToRRule maps a standard 5-field cron (min hour dom month dow) to an
// iCalendar RRULE body (without "RRULE:" prefix) for Google Calendar export.
// Event time-of-day comes from DTSTART; this encodes frequency / weekday / month-day.
// Returns nil when the expression cannot be represented safely as RRULE.
func CronExpressionToRRule(cronExpr string) *string {
	cronExpr = strings.TrimSpace(cronExpr)
	if cronExpr == "" {
		return nil
	}
	// Validate with the same parser the API uses.
	if _, err := cron.ParseStandard(cronExpr); err != nil {
		return nil
	}
	fields := strings.Fields(cronExpr)
	if len(fields) != 5 {
		return nil
	}
	minute, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]

	// Time-of-day is taken from DTSTART; reject odd step patterns on minute/hour that
	// would need MINUTELY/HOURLY series mismatched with a timed DTSTART.
	if strings.HasPrefix(minute, "*/") || strings.HasPrefix(hour, "*/") {
		return nil
	}
	if strings.ContainsAny(minute, "-,") || strings.ContainsAny(hour, "-,") {
		return nil
	}

	var rule string
	switch {
	case dom == "*" && month == "*" && dow == "*":
		rule = "FREQ=DAILY"
	case dom == "*" && month == "*" && dow != "*":
		byday, ok := cronDowToByDay(dow)
		if !ok {
			return nil
		}
		rule = "FREQ=WEEKLY;BYDAY=" + byday
	case dom != "*" && month == "*" && dow == "*":
		byMonthDay, ok := cronFieldToCSV(dom, 1, 31)
		if !ok {
			return nil
		}
		rule = "FREQ=MONTHLY;BYMONTHDAY=" + byMonthDay
	case dom != "*" && month != "*" && dow == "*":
		byMonthDay, ok := cronFieldToCSV(dom, 1, 31)
		if !ok {
			return nil
		}
		byMonth, ok := cronFieldToCSV(month, 1, 12)
		if !ok {
			return nil
		}
		rule = "FREQ=YEARLY;BYMONTH=" + byMonth + ";BYMONTHDAY=" + byMonthDay
	default:
		// Combined DOM+DOW (cron OR semantics) and other mixes are not mapped.
		return nil
	}
	return &rule
}

func cronFieldToCSV(field string, lo, hi int) (string, bool) {
	parts, ok := expandCronIntList(field, lo, hi)
	if !ok || len(parts) == 0 {
		return "", false
	}
	out := make([]string, len(parts))
	for i, n := range parts {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ","), true
}

func expandCronIntList(field string, lo, hi int) ([]int, bool) {
	if field == "*" || strings.HasPrefix(field, "*/") {
		return nil, false
	}
	var result []int
	for _, piece := range strings.Split(field, ",") {
		piece = strings.TrimSpace(piece)
		if piece == "" {
			return nil, false
		}
		if strings.Contains(piece, "-") {
			bounds := strings.Split(piece, "-")
			if len(bounds) != 2 {
				return nil, false
			}
			rangeLo, err1 := strconv.Atoi(strings.TrimSpace(bounds[0]))
			rangeHi, err2 := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err1 != nil || err2 != nil || rangeLo > rangeHi || rangeLo < lo || rangeHi > hi {
				return nil, false
			}
			for n := rangeLo; n <= rangeHi; n++ {
				result = append(result, n)
			}
			continue
		}
		n, err := strconv.Atoi(piece)
		if err != nil || n < lo || n > hi {
			return nil, false
		}
		result = append(result, n)
	}
	return result, true
}

// cronDowToByDay converts cron day-of-week (0-7, names, lists, ranges) to Google BYDAY.
func cronDowToByDay(field string) (string, bool) {
	if field == "*" || strings.HasPrefix(field, "*/") {
		return "", false
	}
	var nums []int
	for _, piece := range strings.Split(field, ",") {
		piece = strings.TrimSpace(piece)
		if piece == "" {
			return "", false
		}
		if strings.Contains(piece, "-") {
			bounds := strings.Split(piece, "-")
			if len(bounds) != 2 {
				return "", false
			}
			lo, ok1 := cronDowTokenToNumber(bounds[0])
			hi, ok2 := cronDowTokenToNumber(bounds[1])
			if !ok1 || !ok2 || lo > hi {
				return "", false
			}
			for n := lo; n <= hi; n++ {
				nums = append(nums, n)
			}
			continue
		}
		n, ok := cronDowTokenToNumber(piece)
		if !ok {
			return "", false
		}
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		return "", false
	}
	names := make([]string, 0, len(nums))
	seen := map[string]struct{}{}
	for _, n := range nums {
		if n == 7 {
			n = 0
		}
		if n < 0 || n > 6 {
			return "", false
		}
		name := cronDowByDay[n]
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return strings.Join(names, ","), true
}

var cronDowByDay = []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

func cronDowTokenToNumber(tok string) (int, bool) {
	tok = strings.ToLower(strings.TrimSpace(tok))
	switch tok {
	case "0", "7", "sun", "sunday":
		return 0, true
	case "1", "mon", "monday":
		return 1, true
	case "2", "tue", "tuesday":
		return 2, true
	case "3", "wed", "wednesday":
		return 3, true
	case "4", "thu", "thursday":
		return 4, true
	case "5", "fri", "friday":
		return 5, true
	case "6", "sat", "saturday":
		return 6, true
	}
	n, err := strconv.Atoi(tok)
	if err != nil || n < 0 || n > 7 {
		return 0, false
	}
	return n, true
}

// MapEventToTaskFields maps a Google event onto task fields for import upsert.
// messengerRelatedUserID is copied from the binding when set (needed for worker reminders).
// Recurring series with a past DTSTART advance start_date to the next occurrence so the task
// stays useful without autoreschedule (imported tasks are excluded from that job).
// One-shot events whose start is already past become status=done (Google does not "complete" them).
// Callers must not apply that done status to a reminder this app exported; see keepExportedReminderOpen.
func MapEventToTaskFields(ev googlecalendar.Event, userID int64, groupID *int64, messengerRelatedUserID *int) (*models.Task, error) {
	start, err := EventStartTime(ev)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(ev.Summary)
	if title == "" {
		title = "(untitled event)"
	}
	rrule := RecurrenceToRRule(ev.Recurrence)
	now := time.Now().UTC()
	if rrule != nil && !start.After(now) {
		next, nextErr := nextStartFromRRule(now, *rrule, start)
		if nextErr == nil {
			start = next
		}
		// If the series has no future occurrence (COUNT/UNTIL exhausted), keep past start → done below.
	}

	task := &models.Task{
		Title:                  title,
		Description:            ev.Description,
		UserID:                 userID,
		GroupID:                groupID,
		MessengerRelatedUserID: messengerRelatedUserID,
		StartDate:              start,
		// FinishDate is completion time in GoReminder — duration lives on task_sync_links.
		RRule: rrule,
	}
	if start.After(now) {
		task.Status = string(models.TaskStatusScheduled)
	} else {
		// Past one-shot (or exhausted series): treat as completed, not overdue scheduled.
		task.Status = string(models.TaskStatusDone)
		finish := now
		if end := EventEndTime(ev); end != nil && !end.After(now) {
			finish = end.UTC()
		} else if !start.After(now) {
			finish = start
		}
		task.FinishDate = &finish
	}
	return task, nil
}

// keepExportedReminderOpen reports that a past one-shot Google echo must not close
// or rewind a reminder this app exported. Google has no completed state, so
// "start already passed" only means the reminder fired. Completion and the
// nightly autoreschedule stay local. Events born in Google (origin=imported)
// still use the done mapping.
func keepExportedReminderOpen(origin models.TaskSyncLinkOrigin, mappedStatus string) bool {
	return origin == models.TaskSyncLinkOriginExported && mappedStatus == string(models.TaskStatusDone)
}

// applyImportedDeliveryChat copies the binding chat onto a task only when the
// task has no delivery chat yet. Binding MRU is the default for events born
// from import (usually the private chat where the calendar was connected).
// A task that already reminds somewhere — a group chat, for example — must
// keep that chat when a Google edit comes back on a both-binding.
func applyImportedDeliveryChat(task *models.Task, bindingMRU *int) {
	if task == nil || task.MessengerRelatedUserID != nil || bindingMRU == nil {
		return
	}
	task.MessengerRelatedUserID = bindingMRU
}

// applyImportedRecurrence copies a Google RRULE onto an existing task while keeping
// cron_expression and rrule mutually exclusive.
//
// A task created in GoReminder with cron_expression is exported to Google as the
// RRULE produced by CronExpressionToRRule, and Google echoes that same rule back
// on every import poll. That echo must not become task.RRule: the row would end
// up with both recurrence fields, which the domain forbids and the worker rejects
// ("cron_expression and rrule are mutually exclusive"). When the imported rule
// differs from the exported derivation (edited in Google, or recurrence removed),
// Google owns the change and replaces cron_expression.
func applyImportedRecurrence(task *models.Task, importedRRule *string) {
	if task == nil {
		return
	}
	if recurrenceFieldSet(task.CronExpression) {
		derived := CronExpressionToRRule(*task.CronExpression)
		if sameRRuleDefinition(importedRRule, derived) {
			return
		}
		task.CronExpression = nil
	}
	task.RRule = importedRRule
}

// sameRRuleDefinition reports whether two RRULE bodies define the same recurrence.
// Formatting Google may introduce on echo is ignored: key order, explicit
// INTERVAL=1 / WKST=MO, BYDAY order and DTSTART (the event start carries it).
// Two unset rules are equal; an unset rule never equals a set one.
func sameRRuleDefinition(a, b *string) bool {
	setA, setB := recurrenceFieldSet(a), recurrenceFieldSet(b)
	if !setA || !setB {
		return setA == setB
	}
	canonA, okA := canonicalRRuleDefinition(a)
	canonB, okB := canonicalRRuleDefinition(b)
	if !okA || !okB {
		return false
	}
	return canonA == canonB
}

// canonicalRRuleDefinition renders an RRULE body in a stable form for comparison.
// Returns false when the rule cannot be parsed.
func canonicalRRuleDefinition(rule *string) (string, bool) {
	opt, err := rrulelib.StrToROption(strings.TrimSpace(*rule))
	if err != nil {
		return "", false
	}
	interval := opt.Interval
	if interval < 1 {
		interval = 1
	}
	parts := []string{"FREQ=" + opt.Freq.String()}
	if interval != 1 {
		parts = append(parts, "INTERVAL="+strconv.Itoa(interval))
	}
	if opt.Wkst != rrulelib.MO {
		parts = append(parts, "WKST="+opt.Wkst.String())
	}
	if opt.Count > 0 {
		parts = append(parts, "COUNT="+strconv.Itoa(opt.Count))
	}
	if !opt.Until.IsZero() {
		parts = append(parts, "UNTIL="+opt.Until.UTC().Format(rrulelib.DateTimeFormat))
	}
	parts = append(parts, canonicalIntList("BYMONTH", opt.Bymonth)...)
	parts = append(parts, canonicalIntList("BYMONTHDAY", opt.Bymonthday)...)
	parts = append(parts, canonicalIntList("BYYEARDAY", opt.Byyearday)...)
	parts = append(parts, canonicalIntList("BYWEEKNO", opt.Byweekno)...)
	parts = append(parts, canonicalIntList("BYSETPOS", opt.Bysetpos)...)
	parts = append(parts, canonicalIntList("BYEASTER", opt.Byeaster)...)
	parts = append(parts, canonicalWeekdayList(opt.Byweekday)...)
	parts = append(parts, canonicalIntList("BYHOUR", opt.Byhour)...)
	parts = append(parts, canonicalIntList("BYMINUTE", opt.Byminute)...)
	parts = append(parts, canonicalIntList("BYSECOND", opt.Bysecond)...)
	return strings.Join(parts, ";"), true
}

func canonicalIntList(key string, values []int) []string {
	if len(values) == 0 {
		return nil
	}
	sorted := make([]int, len(values))
	copy(sorted, values)
	sort.Ints(sorted)
	items := make([]string, len(sorted))
	for i, v := range sorted {
		items[i] = strconv.Itoa(v)
	}
	return []string{key + "=" + strings.Join(items, ",")}
}

func canonicalWeekdayList(values []rrulelib.Weekday) []string {
	if len(values) == 0 {
		return nil
	}
	items := make([]string, len(values))
	for i, wd := range values {
		items[i] = canonicalWeekday(wd)
	}
	sort.Strings(items)
	return []string{"BYDAY=" + strings.Join(items, ",")}
}

// canonicalWeekday renders a weekday with its nth prefix; a bare weekday means n=0
// which RFC 5545 treats the same as +1.
func canonicalWeekday(wd rrulelib.Weekday) string {
	s := wd.String()
	if !strings.HasPrefix(s, "+") && !strings.HasPrefix(s, "-") {
		return "+1" + s
	}
	return s
}

// ApplyDeletePolicy applies binding delete_policy to an imported task.
func ApplyDeletePolicy(policy models.CalendarDeletePolicy, _ *models.Task) (softDelete bool, mute bool) {
	switch policy {
	case models.CalendarDeletePolicyMuteImported:
		return false, true
	case models.CalendarDeletePolicyKeep:
		return false, false
	default:
		return true, false
	}
}

// bindingAllowsTaskExport reports whether local task changes may be pushed to Google for this binding.
func bindingAllowsTaskExport(direction models.CalendarBindingDirection) bool {
	return direction == models.CalendarBindingDirectionExport ||
		direction == models.CalendarBindingDirectionBoth
}

// ShouldExportTask reports whether a task is eligible for calendar export.
// Confirmation children (parent_id set) are not exported separately.
func ShouldExportTask(task *models.Task) bool {
	if task == nil {
		return false
	}
	if task.ParentID != nil {
		return false
	}
	return true
}

// taskMatchesExportBindingGroup reports whether a task is in scope for a binding's optional group filter.
// Bindings without group_id match all eligible tasks.
func taskMatchesExportBindingGroup(task *models.Task, b *models.CalendarBinding) bool {
	if b == nil || task == nil {
		return false
	}
	if b.GroupID == nil {
		return true
	}
	return task.GroupID != nil && *task.GroupID == *b.GroupID
}

// TaskIDFromExtendedProperties reads goreminder_task_id from private extended properties.
func TaskIDFromExtendedProperties(props map[string]string) (int64, bool) {
	if props == nil {
		return 0, false
	}
	raw, ok := props[googlecalendar.PrivateExtendedPropertyTaskID]
	if !ok || raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

// BuildExportEvent builds a Google event payload from a task.
// Recurrence prefers task.RRule; if unset, cron_expression is mapped to RRULE when possible.
// Start/end always use timeZone UTC (task times are stored in UTC); Google requires timeZone
// especially for recurring events (400 Missing time zone definition otherwise).
func BuildExportEvent(task *models.Task, durationMinutes int, existingDurationSeconds *int) *googlecalendar.Event {
	if durationMinutes <= 0 {
		durationMinutes = 30
	}
	start := task.StartDate.UTC()
	dur := time.Duration(durationMinutes) * time.Minute
	if existingDurationSeconds != nil && *existingDurationSeconds > 0 {
		dur = time.Duration(*existingDurationSeconds) * time.Second
	} else if task.FinishDate != nil && task.FinishDate.After(start) {
		dur = task.FinishDate.Sub(start)
	}
	end := start.Add(dur)

	rrule := task.RRule
	if !recurrenceFieldSet(rrule) && recurrenceFieldSet(task.CronExpression) {
		rrule = CronExpressionToRRule(*task.CronExpression)
	}

	const exportTimeZone = "UTC"
	ev := &googlecalendar.Event{
		Summary:     task.Title,
		Description: task.Description,
		Start:       googlecalendar.EventDateTime{DateTime: &start, TimeZone: exportTimeZone},
		End:         googlecalendar.EventDateTime{DateTime: &end, TimeZone: exportTimeZone},
		Recurrence:  RRuleToRecurrence(rrule),
		ExtendedProperties: map[string]string{
			googlecalendar.PrivateExtendedPropertyTaskID: strconv.FormatInt(task.ID, 10),
		},
	}
	return ev
}
