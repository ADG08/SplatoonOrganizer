package availability

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ADG08/SplatoonOrganizer/internal/domain/availability"
	"github.com/ADG08/SplatoonOrganizer/internal/i18n"
)

// Service implements availability use cases. Except members' timezones, everything is
// scoped to a team. Hours are in the team's timezone, passed as ref.
type Service struct {
	repo Repository

	// timezones caches members' timezones (nil = never picked): read on most clicks of an
	// hourly team, written only when a member picks one.
	timezones sync.Map // userID -> *time.Location
	// timezoneWrites serializes the timezone changes, so the cache keeps the last one saved.
	timezoneWrites sync.Mutex
}

// NewService creates a new availability service.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// Week returns the week a team's members currently fill in: the one of the latest weekly
// message of its publication schedule, in the team's timezone.
func (s *Service) Week(schedule availability.Schedule, ref *time.Location) availability.WeekKey {
	return schedule.Week(time.Now(), ref)
}

// SetDayAvailability sets a member's availability for an entire day, in one round trip.
// slots has one entry per slot of the team's layout.
// Selecting at least one slot clears any "unavailable for the week" status.
func (s *Service) SetDayAvailability(ctx context.Context, teamID int64, week availability.WeekKey, userID string, dayIndex int, slots []bool) error {
	var selected []int
	for slot, ok := range slots {
		if ok {
			selected = append(selected, slot)
		}
	}
	return s.repo.SetDayAvailability(ctx, teamID, week, userID, dayIndex, selected)
}

// ToggleWeekUnavailable toggles a member's "unavailable for the whole week" status.
// Marking unavailable also clears all the member's slot selections for the week.
// It returns the new state (true = now marked unavailable).
func (s *Service) ToggleWeekUnavailable(ctx context.Context, teamID int64, week availability.WeekKey, userID string) (bool, error) {
	unavailable, err := s.repo.IsUserWeekUnavailable(ctx, teamID, week, userID)
	if err != nil {
		return false, err
	}

	if unavailable {
		return false, s.repo.DeleteWeekUnavailable(ctx, teamID, week, userID)
	}

	if err := s.repo.DeleteAllUserAvailability(ctx, teamID, week, userID); err != nil {
		return false, err
	}
	return true, s.repo.SetWeekUnavailable(ctx, teamID, week, userID)
}

// ClearWeekUnavailable removes a member's "unavailable for the week" status.
// Opening "Mes dispos" makes the member available again.
func (s *Service) ClearWeekUnavailable(ctx context.Context, teamID int64, week availability.WeekKey, userID string) error {
	return s.repo.DeleteWeekUnavailable(ctx, teamID, week, userID)
}

// ResetWeek deletes every slot selection of the team's week. Used when the slot layout
// changes, since slot indexes of the old layout would be misread with the new one.
func (s *Service) ResetWeek(ctx context.Context, teamID int64, week availability.WeekKey) error {
	return s.repo.DeleteWeekAvailability(ctx, teamID, week)
}

// WeekUnavailableUsers returns the members marked unavailable for a week.
func (s *Service) WeekUnavailableUsers(ctx context.Context, teamID int64, week availability.WeekKey) ([]string, error) {
	return s.repo.WeekUnavailableUsers(ctx, teamID, week)
}

// UserAvailability returns a member's availability for a week.
func (s *Service) UserAvailability(ctx context.Context, teamID int64, week availability.WeekKey, userID string) (map[int]map[int]bool, error) {
	return s.repo.UserAvailability(ctx, teamID, week, userID)
}

// WeeklyMessage returns the team's latest weekly message, or nil when there is none.
func (s *Service) WeeklyMessage(ctx context.Context, teamID int64) (*availability.WeeklyMessage, error) {
	return s.repo.WeeklyMessage(ctx, teamID)
}

// SetWeeklyMessage remembers the team's latest weekly message.
func (s *Service) SetWeeklyMessage(ctx context.Context, teamID int64, msg availability.WeeklyMessage) error {
	return s.repo.SetWeeklyMessage(ctx, teamID, msg)
}

// ForgetWeeklyMessages forgets the weekly messages of a deleted channel, gone with it.
func (s *Service) ForgetWeeklyMessages(ctx context.Context, channelID string) error {
	return s.repo.DeleteWeeklyMessagesIn(ctx, channelID)
}

// AvailabilitySummary returns availability counts per slot for a week.
func (s *Service) AvailabilitySummary(ctx context.Context, teamID int64, week availability.WeekKey) ([]availability.SlotCount, error) {
	return s.repo.AvailabilityCounts(ctx, teamID, week)
}

// AvailabilityUsers returns members per slot for a week.
func (s *Service) AvailabilityUsers(ctx context.Context, teamID int64, week availability.WeekKey) ([]availability.SlotUsers, error) {
	return s.repo.AvailabilityUsers(ctx, teamID, week)
}

// FormatUsersBySlot formats users per slot as a human-readable string.
func (s *Service) FormatUsersBySlot(m *i18n.Messages, layout availability.Layout, ref *time.Location, week availability.WeekKey, users []availability.SlotUsers) string {
	if layout.IsHourly() {
		return s.formatUsersByHour(m, layout, ref, week, users)
	}

	type key struct {
		day  int
		slot int
	}

	group := make(map[key][]string)
	for _, u := range users {
		k := key{day: u.DayIndex, slot: u.SlotIndex}
		for _, id := range u.UserIDs {
			group[k] = append(group[k], "<@"+id+">")
		}
	}

	var b strings.Builder
	for day := range availability.DaysPerWeek {
		parts := make([]string, 0, layout.Len())
		for slot := 0; slot < layout.Len(); slot++ {
			k := key{day: day, slot: slot}
			mentions := group[k]
			value := "—"
			if len(mentions) > 0 {
				value = strings.Join(mentions, ", ")
			}
			parts = append(parts, m.SlotLabel(layout, slot)+" : "+value)
		}
		fmt.Fprintf(&b, "• **%s** · %s\n", m.Days[day], strings.Join(parts, " · "))
	}
	return b.String()
}

// formatUsersByHour lists, per day, each user with their ranges of consecutive hours.
func (s *Service) formatUsersByHour(m *i18n.Messages, layout availability.Layout, ref *time.Location, week availability.WeekKey, users []availability.SlotUsers) string {
	byDay := usersByDay(layout, users)

	var b strings.Builder
	b.WriteString("*" + m.YourTimezoneNote + "*\n")
	for day := range availability.DaysPerWeek {
		if len(byDay[day]) == 0 {
			fmt.Fprintf(&b, "\n**%s** · —\n", m.Days[day])
			continue
		}
		fmt.Fprintf(&b, "\n**%s**\n", m.Days[day])
		for _, line := range s.dayUserLines(m, layout, ref, week, day, byDay[day]) {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// FormatDayUsers lists who is available on one day, one line per user with their ranges.
func (s *Service) FormatDayUsers(m *i18n.Messages, layout availability.Layout, ref *time.Location, week availability.WeekKey, users []availability.SlotUsers, dayIndex int) string {
	byUser := usersByDay(layout, users)[dayIndex]
	if len(byUser) == 0 {
		return m.NobodyThatDay
	}

	var b strings.Builder
	if layout.IsHourly() {
		b.WriteString("-# " + m.YourTimezoneNote + "\n")
	}
	b.WriteString(strings.Join(s.dayUserLines(m, layout, ref, week, dayIndex, byUser), "\n"))
	return b.String()
}

// usersByDay indexes availabilities as byDay[day][userID][slot] = available.
func usersByDay(layout availability.Layout, users []availability.SlotUsers) []map[string][]bool {
	byDay := make([]map[string][]bool, availability.DaysPerWeek)
	for _, u := range users {
		if u.DayIndex < 0 || u.DayIndex >= availability.DaysPerWeek || !layout.Valid(u.SlotIndex) {
			continue
		}
		if byDay[u.DayIndex] == nil {
			byDay[u.DayIndex] = make(map[string][]bool)
		}
		for _, id := range u.UserIDs {
			if byDay[u.DayIndex][id] == nil {
				byDay[u.DayIndex][id] = make([]bool, layout.Len())
			}
			byDay[u.DayIndex][id][u.SlotIndex] = true
		}
	}
	return byDay
}

// dayUserLines renders one line per user of a day, earliest availability first.
// Consecutive hours are merged into one range: 14h to minuit shows as "14:00 – 00:00".
func (s *Service) dayUserLines(m *i18n.Messages, layout availability.Layout, ref *time.Location, week availability.WeekKey, day int, byUser map[string][]bool) []string {
	firstSlot := func(slots []bool) int {
		for slot, ok := range slots {
			if ok {
				return slot
			}
		}
		return len(slots)
	}
	ids := make([]string, 0, len(byUser))
	for id := range byUser {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(firstSlot(byUser[a]), firstSlot(byUser[b])), cmp.Compare(a, b))
	})

	lines := make([]string, 0, len(ids))
	for _, id := range ids {
		slots := byUser[id]
		var ranges []string
		for slot := 0; slot < len(slots); slot++ {
			if !slots[slot] {
				continue
			}
			if !layout.IsHourly() {
				ranges = append(ranges, m.SlotLabel(layout, slot))
				continue
			}
			end := slot + 1
			for end < len(slots) && slots[end] {
				end++
			}
			ranges = append(ranges, s.slotTime(m, layout, ref, week, day, slot)+" – "+s.slotTime(m, layout, ref, week, day, end))
			slot = end
		}
		lines = append(lines, fmt.Sprintf("<@%s> : %s", id, strings.Join(ranges, ", ")))
	}
	return lines
}

// slotTime renders the start of a slot (or the end of the previous one) as a Discord
// timestamp, which each member sees in their own timezone.
func (s *Service) slotTime(m *i18n.Messages, layout availability.Layout, ref *time.Location, week availability.WeekKey, dayIndex, slot int) string {
	t, err := layout.SlotStart(week, dayIndex, slot, ref)
	if err != nil {
		return m.HourLabel(layout.StartHour + slot)
	}
	return fmt.Sprintf("<t:%d:t>", t.Unix())
}

// FormatUnavailableUsers formats the users marked unavailable for the week as a mention list.
// Returns an empty string when nobody is marked unavailable.
func (s *Service) FormatUnavailableUsers(m *i18n.Messages, userIDs []string) string {
	if len(userIDs) == 0 {
		return ""
	}
	mentions := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		mentions = append(mentions, "<@"+id+">")
	}
	return fmt.Sprintf(m.UnavailableUsers, strings.Join(mentions, ", "))
}
