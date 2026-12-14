package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"novastream/models"
)

func (r *pgWatchRoomRepo) listMembers(ctx context.Context, roomID string) ([]models.WatchRoomMember, error) {
	rows, err := r.pool.Query(ctx, `WITH people AS (
			SELECT creator_profile_id AS profile_id FROM watch_rooms WHERE id=$1
			UNION
			SELECT profile_id FROM watch_room_invites WHERE room_id=$1
		)
		SELECT p.profile_id,u.name,u.color,u.icon_url,COALESCE(m.client_id,''),
			(p.profile_id=r.creator_profile_id),COALESCE(m.ready,false),COALESCE(m.buffering,false),
			(m.profile_id IS NOT NULL),COALESCE(m.joined_at,r.created_at),
			COALESCE(m.last_seen_at,r.created_at - interval '1 day'),COALESCE(m.capabilities,'{}'::jsonb)
		FROM people p
		JOIN watch_rooms r ON r.id=$1
		JOIN users u ON u.id=p.profile_id
		LEFT JOIN watch_room_members m ON m.room_id=r.id AND m.profile_id=p.profile_id
		ORDER BY (p.profile_id=r.creator_profile_id) DESC,COALESCE(m.joined_at,r.created_at),u.name`, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := make([]models.WatchRoomMember, 0)
	for rows.Next() {
		var m models.WatchRoomMember
		var capabilities []byte
		if err := rows.Scan(&m.ProfileID, &m.Name, &m.Color, &m.IconURL, &m.ClientID, &m.IsCreator, &m.Ready, &m.Buffering, &m.Joined, &m.JoinedAt, &m.LastSeenAt, &capabilities); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(capabilities, &m.Capabilities); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	guestRows, err := r.pool.Query(ctx, `SELECT guest_id,name,client_id,ready,buffering,joined_at,last_seen_at,capabilities
		FROM watch_room_guest_members WHERE room_id=$1 ORDER BY joined_at,name`, roomID)
	if err != nil {
		return nil, err
	}
	defer guestRows.Close()
	for guestRows.Next() {
		var m models.WatchRoomMember
		var guestID string
		var capabilities []byte
		if err := guestRows.Scan(&guestID, &m.Name, &m.ClientID, &m.Ready, &m.Buffering, &m.JoinedAt, &m.LastSeenAt, &capabilities); err != nil {
			return nil, err
		}
		m.ProfileID = "guest:" + guestID
		m.IsGuest = true
		m.Joined = true
		if err := json.Unmarshal(capabilities, &m.Capabilities); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, guestRows.Err()
}

func scanWatchRoom(row pgx.Row) (*models.WatchRoom, error) {
	room, err := scanWatchRoomRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return room, err
}

func scanWatchRoomRow(row pgx.Row) (*models.WatchRoom, error) {
	var room models.WatchRoom
	var params, episode []byte
	if err := row.Scan(&room.ID, &room.CreatorProfileID, &room.CreatorName, &room.Title, &room.MediaType, &room.ItemID,
		&room.PosterURL, &room.BackdropURL, &params, &room.Status, &room.WaitingForReady, &room.Position, &room.Duration, &room.Revision,
		&room.UpdatedBy, &room.AnchorUpdatedAt, &room.CreatedAt, &room.ExpiresAt, &room.EndedAt, &room.EndReason, &episode); err != nil {
		return nil, err
	}
	if len(episode) > 0 {
		room.Episode = &models.WatchRoomEpisode{}
		if err := json.Unmarshal(episode, room.Episode); err != nil {
			return nil, err
		}
	}
	if err := json.Unmarshal(params, &room.Params); err != nil {
		return nil, err
	}
	if room.Params == nil {
		room.Params = map[string]string{}
	}
	return &room, nil
}

// marshalWatchRoomEpisode returns nil (SQL NULL) for a nil episode.
func marshalWatchRoomEpisode(episode *models.WatchRoomEpisode) ([]byte, error) {
	if episode == nil {
		return nil, nil
	}
	b, err := json.Marshal(episode)
	if err != nil {
		return nil, fmt.Errorf("marshal watch room episode: %w", err)
	}
	return b, nil
}
