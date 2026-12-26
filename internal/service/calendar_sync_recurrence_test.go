package service

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mock_repository "github.com/boskuv/goreminder/internal/mocks/repository"
	"github.com/boskuv/goreminder/internal/models"
	"github.com/boskuv/goreminder/pkg/googlecalendar"
)

func TestApplyImportedRecurrence(t *testing.T) {
	t.Run("echo of exported cron keeps cron", func(t *testing.T) {
		task := &models.Task{ID: 1, CronExpression: ptrString("20 14 * * 1-5")}
		applyImportedRecurrence(task, ptrString("FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR"))
		require.NotNil(t, task.CronExpression)
		assert.Equal(t, "20 14 * * 1-5", *task.CronExpression)
		assert.Nil(t, task.RRule)
	})

	t.Run("echo with google formatting keeps cron", func(t *testing.T) {
		task := &models.Task{ID: 1, CronExpression: ptrString("20 14 * * 1-5")}
		applyImportedRecurrence(task, ptrString("FREQ=WEEKLY;INTERVAL=1;WKST=MO;BYDAY=FR,MO,TU,WE,TH"))
		require.NotNil(t, task.CronExpression)
		assert.Equal(t, "20 14 * * 1-5", *task.CronExpression)
		assert.Nil(t, task.RRule)
	})

	t.Run("changed google rule replaces cron", func(t *testing.T) {
		task := &models.Task{ID: 1, CronExpression: ptrString("20 14 * * 1-5")}
		applyImportedRecurrence(task, ptrString("FREQ=DAILY"))
		assert.Nil(t, task.CronExpression)
		require.NotNil(t, task.RRule)
		assert.Equal(t, "FREQ=DAILY", *task.RRule)
	})

	t.Run("recurrence removed in google clears cron", func(t *testing.T) {
		task := &models.Task{ID: 1, CronExpression: ptrString("20 14 * * 1-5")}
		applyImportedRecurrence(task, nil)
		assert.Nil(t, task.CronExpression)
		assert.Nil(t, task.RRule)
	})

	t.Run("unmappable cron echo keeps cron", func(t *testing.T) {
		task := &models.Task{ID: 1, CronExpression: ptrString("*/5 * * * *")}
		applyImportedRecurrence(task, nil)
		require.NotNil(t, task.CronExpression)
		assert.Equal(t, "*/5 * * * *", *task.CronExpression)
		assert.Nil(t, task.RRule)
	})

	t.Run("rrule task follows google", func(t *testing.T) {
		task := &models.Task{ID: 1, RRule: ptrString("FREQ=DAILY")}
		applyImportedRecurrence(task, ptrString("FREQ=WEEKLY;BYDAY=MO"))
		assert.Nil(t, task.CronExpression)
		require.NotNil(t, task.RRule)
		assert.Equal(t, "FREQ=WEEKLY;BYDAY=MO", *task.RRule)
	})
}

func TestSameRRuleDefinition(t *testing.T) {
	assert.True(t, sameRRuleDefinition(nil, nil))
	assert.True(t, sameRRuleDefinition(ptrString(""), nil))
	assert.False(t, sameRRuleDefinition(ptrString("FREQ=DAILY"), nil))
	assert.True(t, sameRRuleDefinition(
		ptrString("FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR"),
		ptrString("FREQ=WEEKLY;INTERVAL=1;WKST=MO;BYDAY=FR,MO,TU,WE,TH"),
	))
	assert.True(t, sameRRuleDefinition(
		ptrString("FREQ=WEEKLY;BYDAY=MO"),
		ptrString("FREQ=WEEKLY;BYDAY=+1MO"),
	))
	assert.False(t, sameRRuleDefinition(
		ptrString("FREQ=WEEKLY;BYDAY=MO"),
		ptrString("FREQ=WEEKLY;BYDAY=TU"),
	))
	assert.False(t, sameRRuleDefinition(ptrString("FREQ=DAILY"), ptrString("FREQ=DAILY;INTERVAL=2")))
	assert.False(t, sameRRuleDefinition(ptrString("FREQ=DAILY;COUNT=3"), ptrString("FREQ=DAILY")))
	assert.False(t, sameRRuleDefinition(ptrString("FREQ=DAILY;UNTIL=20261231T000000Z"), ptrString("FREQ=DAILY")))
	assert.False(t, sameRRuleDefinition(ptrString("FREQ=NOTAFREQ"), ptrString("FREQ=DAILY")))
}

type cronSyncFixture struct {
	svc       *CalendarSyncService
	task      *models.Task
	scheduler *recordingImportedScheduler
	binding   *models.CalendarBinding
}

func newCronSyncFixture(t *testing.T, cronExpr string, start time.Time, expectUpdate bool, assertUpdated func(*testing.T, *models.Task)) *cronSyncFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	mru := 4
	task := &models.Task{
		ID:                     4352,
		Title:                  "delete event",
		UserID:                 1,
		StartDate:              start,
		Status:                 string(models.TaskStatusScheduled),
		CronExpression:         ptrString(cronExpr),
		MessengerRelatedUserID: &mru,
	}
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(4352)).
		Return(task, nil)
	if expectUpdate {
		tasks.EXPECT().
			UpdateTask(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, updated *models.Task) error {
				if assertUpdated != nil {
					assertUpdated(t, updated)
				}
				return nil
			})
	}

	scheduler := &recordingImportedScheduler{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			ID:               9,
			TaskID:           4352,
			Origin:           models.TaskSyncLinkOriginExported,
			GoogleCalendarID: "cal",
			GoogleEventID:    "evt",
		}},
		importedScheduler: scheduler,
		logger:            zerolog.Nop(),
	}
	binding := &models.CalendarBinding{
		ID:               1,
		UserID:           1,
		GoogleCalendarID: "cal",
		Direction:        models.CalendarBindingDirectionBoth,
	}
	return &cronSyncFixture{svc: svc, task: task, scheduler: scheduler, binding: binding}
}

func TestUpsertImportedEvent_CronEchoKeepsCronOnly(t *testing.T) {
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	fx := newCronSyncFixture(t, "20 14 * * 1-5", start, false, nil)

	err := fx.svc.upsertImportedEvent(context.Background(), fx.binding, googlecalendar.Event{
		ID:         "evt",
		Summary:    "delete event",
		Status:     "confirmed",
		Start:      googlecalendar.EventDateTime{DateTime: &start},
		Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR"},
		ETag:       "etag",
		Updated:    time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Empty(t, fx.scheduler.schedules, "cron echo must not republish the schedule")
	require.NotNil(t, fx.task.CronExpression)
	assert.Equal(t, "20 14 * * 1-5", *fx.task.CronExpression)
	assert.Nil(t, fx.task.RRule)
}

func TestUpsertImportedEvent_CronEchoWithGoogleFormattingKeepsCronOnly(t *testing.T) {
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	fx := newCronSyncFixture(t, "20 14 * * 1-5", start, false, nil)

	err := fx.svc.upsertImportedEvent(context.Background(), fx.binding, googlecalendar.Event{
		ID:         "evt",
		Summary:    "delete event",
		Status:     "confirmed",
		Start:      googlecalendar.EventDateTime{DateTime: &start},
		Recurrence: []string{"RRULE:FREQ=WEEKLY;INTERVAL=1;WKST=MO;BYDAY=FR,MO,TU,WE,TH"},
		ETag:       "etag",
		Updated:    time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Empty(t, fx.scheduler.schedules, "semantically equal echo must not republish the schedule")
	require.NotNil(t, fx.task.CronExpression)
	assert.Nil(t, fx.task.RRule)
}

func TestUpsertImportedEvent_GoogleRuleChangeReplacesCron(t *testing.T) {
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	fx := newCronSyncFixture(t, "20 14 * * 1-5", start, true, func(t *testing.T, updated *models.Task) {
		assert.Nil(t, updated.CronExpression, "cron must be cleared when google owns the rule")
		require.NotNil(t, updated.RRule)
		assert.Equal(t, "FREQ=DAILY", *updated.RRule)
	})

	err := fx.svc.upsertImportedEvent(context.Background(), fx.binding, googlecalendar.Event{
		ID:         "evt",
		Summary:    "delete event",
		Status:     "confirmed",
		Start:      googlecalendar.EventDateTime{DateTime: &start},
		Recurrence: []string{"RRULE:FREQ=DAILY"},
		ETag:       "etag",
		Updated:    time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Len(t, fx.scheduler.schedules, 1)
	require.NotNil(t, fx.scheduler.schedules[0].RRule)
	assert.Equal(t, "FREQ=DAILY", *fx.scheduler.schedules[0].RRule)
	assert.Nil(t, fx.scheduler.schedules[0].CronExpression)
}

func TestUpsertImportedEvent_GoogleRecurrenceRemovedClearsCron(t *testing.T) {
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	fx := newCronSyncFixture(t, "20 14 * * 1-5", start, true, func(t *testing.T, updated *models.Task) {
		assert.Nil(t, updated.CronExpression, "removing recurrence in google must clear cron")
		assert.Nil(t, updated.RRule)
	})

	err := fx.svc.upsertImportedEvent(context.Background(), fx.binding, googlecalendar.Event{
		ID:      "evt",
		Summary: "delete event",
		Status:  "confirmed",
		Start:   googlecalendar.EventDateTime{DateTime: &start},
		ETag:    "etag",
		Updated: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Len(t, fx.scheduler.schedules, 1, "dropping recurrence must republish the one-shot schedule")
}

func TestUpsertImportedEvent_UnmappableCronEchoKeepsCron(t *testing.T) {
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	fx := newCronSyncFixture(t, "*/5 * * * *", start, false, nil)

	err := fx.svc.upsertImportedEvent(context.Background(), fx.binding, googlecalendar.Event{
		ID:      "evt",
		Summary: "delete event",
		Status:  "confirmed",
		Start:   googlecalendar.EventDateTime{DateTime: &start},
		ETag:    "etag",
		Updated: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Empty(t, fx.scheduler.schedules)
	require.NotNil(t, fx.task.CronExpression)
	assert.Equal(t, "*/5 * * * *", *fx.task.CronExpression)
	assert.Nil(t, fx.task.RRule)
}
