package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	appavailability "github.com/ADG08/SplatoonOrganizer/internal/application/availability"
	appteam "github.com/ADG08/SplatoonOrganizer/internal/application/team"
	"github.com/ADG08/SplatoonOrganizer/internal/domain/team"
	"github.com/bwmarrin/discordgo"
)

// guildEventTimeout bounds what is done for a guild event, outside of any interaction.
const guildEventTimeout = 10 * time.Second

// GuildMembership pauses the weekly messages of the guilds the bot is removed from, and
// resumes them when the bot is added back: their teams are kept meanwhile. It also has
// the bot introduce itself in the guilds it joins, and takes the channels and roles
// deleted from a guild off its teams.
type GuildMembership struct {
	teams    *appteam.Service
	availSvc *appavailability.Service
	welcome  *WelcomeHandler
}

// NewGuildMembership creates the guild join and leave handlers.
func NewGuildMembership(teams *appteam.Service, availSvc *appavailability.Service, welcome *WelcomeHandler) *GuildMembership {
	return &GuildMembership{teams: teams, availSvc: availSvc, welcome: welcome}
}

// OnGuildCreate resumes a guild when the bot joins it, or finds it again on startup, and
// catches up on the channels and roles deleted meanwhile.
func (g *GuildMembership) OnGuildCreate(s *discordgo.Session, e *discordgo.GuildCreate) {
	if e.Guild == nil {
		return
	}
	// On startup, Discord announces every guild again: only a recent one is a new join.
	if time.Since(e.JoinedAt) < time.Minute {
		slog.Info("bot added to a guild", "guild", e.ID, "members", e.MemberCount)
		g.welcome.Welcome(s, e.Guild)
	}
	if g.setActive(e.ID, true) {
		slog.Info("guild resumed", "guild", e.ID)
	}
	g.catchUp(s, e.Guild)
}

// OnGuildDelete pauses a guild the bot was removed from. A Discord outage also sends it,
// marked unavailable: that one is not a removal.
func (g *GuildMembership) OnGuildDelete(_ *discordgo.Session, e *discordgo.GuildDelete) {
	if e.Guild == nil || e.Unavailable {
		return
	}
	var name string // the guild is no longer known by its ID
	if e.BeforeDelete != nil {
		name = e.BeforeDelete.Name
	}
	slog.Info("bot removed from a guild, guild paused", "guild", e.ID, "name", name)
	g.setActive(e.ID, false)
	g.welcome.Forget(e.ID)
}

// OnChannelDelete takes a deleted channel off the teams posting there.
func (g *GuildMembership) OnChannelDelete(s *discordgo.Session, e *discordgo.ChannelDelete) {
	if e.Channel == nil || e.GuildID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), guildEventTimeout)
	defer cancel()
	g.welcome.ChannelGone(ctx, e.GuildID, func(channelID string) bool { return channelID == e.ID })
	g.channelGone(ctx, s, e.GuildID, e.ID)
}

// OnGuildRoleDelete takes a deleted role off the teams mentioning it.
func (g *GuildMembership) OnGuildRoleDelete(_ *discordgo.Session, e *discordgo.GuildRoleDelete) {
	ctx, cancel := context.WithTimeout(context.Background(), guildEventTimeout)
	defer cancel()
	g.roleGone(ctx, e.GuildID, e.RoleID)
}

// setActive saves whether the guild's teams are active, and reports whether one changed.
func (g *GuildMembership) setActive(guildID string, active bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	changed, err := g.teams.SetGuildActive(ctx, guildID, active)
	if err != nil {
		slog.ErrorContext(ctx, "set guild active", "guild", guildID, "active", active, "err", err)
	}
	return changed
}

// catchUp handles the channels and roles deleted from the guild while the bot was away:
// Discord only tells about a deletion when it happens.
func (g *GuildMembership) catchUp(s *discordgo.Session, guild *discordgo.Guild) {
	ctx, cancel := context.WithTimeout(context.Background(), guildEventTimeout)
	defer cancel()
	teams, err := g.teams.List(ctx, guild.ID)
	if err != nil {
		slog.ErrorContext(ctx, "list teams", "guild", guild.ID, "err", err)
		return
	}
	channels, roles, known := deletedWhileAway(guild, teams)
	if !known {
		return
	}
	g.welcome.ChannelGone(ctx, guild.ID, func(channelID string) bool { return !hasChannel(guild, channelID) })
	for _, channelID := range channels {
		g.channelGone(ctx, s, guild.ID, channelID)
	}
	for _, roleID := range roles {
		g.roleGone(ctx, guild.ID, roleID)
	}
}

// deletedWhileAway returns the channels and roles of the teams that the guild no longer
// has. known is false when the guild's channels and roles aren't known, as for a guild
// unavailable during an outage: nothing can be told missing then.
func deletedWhileAway(guild *discordgo.Guild, teams []*team.Team) (channels, roles []string, known bool) {
	if guild.Unavailable || len(guild.Channels) == 0 || len(guild.Roles) == 0 {
		return nil, nil, false
	}
	roleIDs := make(map[string]bool, len(guild.Roles))
	for _, r := range guild.Roles {
		roleIDs[r.ID] = true
	}
	seen := make(map[string]bool)
	for _, t := range teams {
		if t.ChannelID != "" && !hasChannel(guild, t.ChannelID) && !seen[t.ChannelID] {
			seen[t.ChannelID] = true
			channels = append(channels, t.ChannelID)
		}
		if t.RoleID != "" && !roleIDs[t.RoleID] && !seen[t.RoleID] {
			seen[t.RoleID] = true
			roles = append(roles, t.RoleID)
		}
	}
	return channels, roles, true
}

// hasChannel reports whether the guild has the channel.
func hasChannel(guild *discordgo.Guild, channelID string) bool {
	for _, c := range guild.Channels {
		if c.ID == channelID {
			return true
		}
	}
	return false
}

// channelGone takes a deleted channel off the guild's teams, which have to be given another
// one to publish again, and tells the guild's admins in its system channel: without it,
// they would only notice the missing weekly message.
func (g *GuildMembership) channelGone(ctx context.Context, s *discordgo.Session, guildID, channelID string) {
	teams, err := g.teams.ForgetChannel(ctx, guildID, channelID)
	if err != nil {
		slog.ErrorContext(ctx, "forget deleted channel", "guild", guildID, "err", err)
	}
	if len(teams) == 0 {
		return
	}
	// The weekly messages went with the channel.
	if err := g.availSvc.ForgetWeeklyMessages(ctx, channelID); err != nil {
		slog.ErrorContext(ctx, "forget weekly messages of deleted channel", "guild", guildID, "err", err)
	}
	for _, t := range teams {
		slog.InfoContext(ctx, "team channel deleted", "guild", guildID, "team", t.Name)
		notifyAdmins(ctx, s, guildID, fmt.Sprintf(t.Messages().ChannelDeleted, t.Name))
	}
	g.welcome.Refresh(s, guildID)
}

// roleGone takes a deleted role off the guild's teams, which then mention nobody.
func (g *GuildMembership) roleGone(ctx context.Context, guildID, roleID string) {
	teams, err := g.teams.ForgetRole(ctx, guildID, roleID)
	if err != nil {
		slog.ErrorContext(ctx, "forget deleted role", "guild", guildID, "err", err)
	}
	for _, t := range teams {
		slog.InfoContext(ctx, "team role deleted", "guild", guildID, "team", t.Name)
	}
}

// notifyAdmins posts a message in the guild's system channel, without mentioning anyone.
// A guild without one, or where the bot can't post there, isn't told.
func notifyAdmins(ctx context.Context, s *discordgo.Session, guildID, content string) {
	guild, err := s.State.Guild(guildID)
	if err != nil || guild.SystemChannelID == "" || !botCanPost(s, guild.SystemChannelID) {
		slog.InfoContext(ctx, "no system channel to tell the admins in", "guild", guildID)
		return
	}
	if _, err := s.ChannelMessageSendComplex(guild.SystemChannelID, &discordgo.MessageSend{
		Content:         content,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}, discordgo.WithContext(ctx)); err != nil {
		slog.ErrorContext(ctx, "tell the admins", "guild", guildID, "err", err)
	}
}
