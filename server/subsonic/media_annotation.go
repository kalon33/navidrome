package subsonic

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/navidrome/navidrome/core/scrobbler"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/plugins/capabilities"
	"github.com/navidrome/navidrome/server/events"
	"github.com/navidrome/navidrome/server/subsonic/responses"
	"github.com/navidrome/navidrome/utils/req"
)

// maxRating is the highest value accepted by the Subsonic spec for setRating. 0 clears the rating.
const maxRating = 5

func (api *Router) SetRating(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	id, err := p.String("id")
	if err != nil {
		return nil, err
	}
	rating64, err := p.Int64("rating")
	if err != nil {
		return nil, err
	}
	// Out-of-range values would otherwise land in average_rating, which every user sees.
	// Check before narrowing to int, so a value like 4294967296 cannot wrap into range on 32-bit builds.
	if rating64 < 0 || rating64 > maxRating {
		return nil, newError(responses.ErrorGeneric, "Invalid rating: %d. Must be between 0 and %d", rating64, maxRating)
	}
	rating := int(rating64)

	log.Debug(r, "Setting rating", "rating", rating, "id", id)
	err = api.setRating(r.Context(), id, rating)
	if err != nil {
		log.Error(r, err)
		return nil, err
	}

	return newResponse(), nil
}

func (api *Router) setRating(ctx context.Context, id string, rating int) error {
	var repo model.AnnotatedRepository
	var resource string

	entity, err := model.GetEntityByID(ctx, api.ds, id)
	if err != nil {
		return err
	}
	switch entity.(type) {
	case *model.Artist:
		repo = api.ds.Artist()
		resource = "artist"
	case *model.Album:
		repo = api.ds.Album()
		resource = "album"
	case *model.Playlist:
		repo = api.ds.Playlist()
		resource = "playlist"
	default:
		repo = api.ds.MediaFile()
		resource = "song"
	}
	err = repo.SetRating(ctx, rating, id)
	if err != nil {
		return err
	}
	event := &events.RefreshResource{}
	api.broker.SendMessage(ctx, event.With(resource, id))
	return nil
}

func (api *Router) Star(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	ids := p.Strings("id")
	albumIds := p.Strings("albumId")
	artistIds := p.Strings("artistId")
	if len(ids)+len(albumIds)+len(artistIds) == 0 {
		return nil, newError(responses.ErrorMissingParameter, "Required id parameter is missing")
	}
	ids = append(ids, albumIds...)
	ids = append(ids, artistIds...)

	err := api.setStar(r.Context(), true, ids...)
	if err != nil {
		return nil, err
	}

	return newResponse(), nil
}

func (api *Router) Unstar(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	ids := p.Strings("id")
	albumIds := p.Strings("albumId")
	artistIds := p.Strings("artistId")
	if len(ids)+len(albumIds)+len(artistIds) == 0 {
		return nil, newError(responses.ErrorMissingParameter, "Required id parameter is missing")
	}
	ids = append(ids, albumIds...)
	ids = append(ids, artistIds...)

	err := api.setStar(r.Context(), false, ids...)
	if err != nil {
		return nil, err
	}

	return newResponse(), nil
}

func (api *Router) setStar(ctx context.Context, star bool, ids ...string) error {
	if len(ids) == 0 {
		log.Warn(ctx, "Cannot star/unstar an empty list of ids")
		return nil
	}
	log.Debug(ctx, "Changing starred", "ids", ids, "starred", star)
	err := api.ds.WithTxImmediate(func(tx model.DataStore) error {
		event := &events.RefreshResource{}
		changed := false
		for _, id := range ids {
			var repo model.AnnotatedRepository
			var resource string
			entity, err := model.GetEntityByID(ctx, tx, id)
			if err != nil {
				if !errors.Is(err, model.ErrNotFound) {
					return err
				}
				log.Warn(ctx, "Cannot star/unstar unknown id, skipping", "id", id)
				continue
			}
			switch entity.(type) {
			case *model.Artist:
				repo = tx.Artist()
				resource = "artist"
			case *model.Album:
				repo = tx.Album()
				resource = "album"
			case *model.Playlist:
				repo = tx.Playlist()
				resource = "playlist"
			default:
				repo = tx.MediaFile()
				resource = "song"
			}
			if err := repo.SetStar(ctx, star, id); err != nil {
				return err
			}
			event = event.With(resource, id)
			changed = true
		}
		// Skip the broadcast when nothing changed: an empty RefreshResource
		// serializes as a "{*:*}" wildcard, forcing every client to refresh.
		if changed {
			api.broker.SendMessage(ctx, event)
		}
		return nil
	})
	if err != nil {
		log.Error(ctx, err)
		return err
	}
	return nil
}

func (api *Router) Scrobble(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	ids := p.Strings("id")
	if len(ids) == 0 {
		return nil, newError(responses.ErrorMissingParameter, "missing parameter: 'id'")
	}
	times, _ := p.Times("time")
	if len(times) > 0 && len(times) != len(ids) {
		return nil, newError(responses.ErrorGeneric, "Wrong number of timestamps: %d, should be %d", len(times), len(ids))
	}
	submission := p.BoolOr("submission", true)
	position := p.IntOr("position", 0)
	ctx := r.Context()

	if submission {
		err := api.scrobblerSubmit(ctx, ids, times)
		if err != nil {
			log.Error(ctx, "Error registering scrobbles", "ids", ids, "times", times, err)
		}
	} else {
		if len(ids) > 1 {
			log.Warn(ctx, "Multiple ids sent to a nowPlaying notification, only the first one will be used", "ids", ids)
		}
		err := api.scrobblerNowPlaying(ctx, ids[0], position)
		if err != nil {
			log.Error(ctx, "Error setting NowPlaying", "id", ids[0], err)
		}
	}

	return newResponse(), nil
}

func (api *Router) scrobblerSubmit(ctx context.Context, ids []string, times []time.Time) error {
	var submissions []scrobbler.Submission
	log.Debug(ctx, "Scrobbling tracks", "ids", ids, "times", times)
	for i, id := range ids {
		// Podcast episodes are not library media files and carry no
		// scrobble metadata; record their listen state instead and keep
		// them out of the music scrobble batch.
		if strings.HasPrefix(id, "ep-") {
			api.markEpisodePlayed(ctx, id)
			continue
		}
		var t time.Time
		if len(times) > 0 {
			t = times[i]
		} else {
			t = time.Now()
		}
		submissions = append(submissions, scrobbler.Submission{TrackID: id, Timestamp: t})
	}

	return api.scrobbler.Submit(ctx, submissions)
}

func (api *Router) scrobblerNowPlaying(ctx context.Context, trackId string, position int) error {
	// Podcast episodes are not library media files; they have no Now Playing
	// metadata to report, so skip them silently.
	if strings.HasPrefix(trackId, "ep-") {
		return nil
	}

	mf, err := api.ds.MediaFile().Get(ctx, trackId)
	if err != nil {
		return err
	}
	if mf == nil {
		return fmt.Errorf(`ID "%s" not found`, trackId)
	}

	player, _ := request.PlayerFrom(ctx)
	username, _ := request.UsernameFrom(ctx)
	client, _ := request.ClientFrom(ctx)
	clientId, ok := request.ClientUniqueIdFrom(ctx)
	if !ok {
		clientId = player.ID
	}

	log.Info(ctx, "Now Playing", "title", mf.Title, "artist", mf.Artist, "user", username, "player", player.Name, "position", position)
	return api.scrobbler.ReportPlayback(ctx, scrobbler.ReportPlaybackParams{
		MediaId:      trackId,
		PositionMs:   int64(position) * 1000,
		State:        scrobbler.StatePlaying,
		PlaybackRate: 1.0,
		ClientId:     clientId,
		ClientName:   client,
	})
}

func (api *Router) ReportPlayback(r *http.Request) (*responses.Subsonic, error) {
	params, mediaType, err := reportPlaybackParams(r)
	if err != nil {
		return nil, err
	}
	mediaId := params.MediaId

	ctx := r.Context()
	// OpenSubsonic defines mediaType as either song or podcast; anything else
	// is treated as a song for the benefit of older clients.
	if mediaType != "song" && mediaType != "podcast" {
		log.Warn(ctx, "reportPlayback received unsupported mediaType", "mediaType", mediaType, "mediaId", mediaId)
	}

	player, _ := request.PlayerFrom(ctx)
	client, _ := request.ClientFrom(ctx)
	clientId, ok := request.ClientUniqueIdFrom(ctx)
	if !ok {
		clientId = player.ID
	}
	params.ClientId = clientId
	params.ClientName = client

	// Podcast episodes are not library media files. Resolve them through the
	// podcast plugin so the report runs through the regular playback session,
	// and so the listen state follows the account across devices. The ep-
	// prefix keeps older clients that report episodes as songs working.
	episode, err := api.resolvePodcastEpisode(ctx, mediaId, mediaType)
	if err != nil {
		return nil, err
	}
	if episode != nil {
		channelTitle := api.podcastChannelTitle(ctx, episode.ChannelID)
		params.Resolved = episodeMediaFile(ctx, *episode, channelTitle)
	}

	err = api.scrobbler.ReportPlayback(ctx, params)
	if err != nil {
		log.Error(ctx, "Error in ReportPlayback", "mediaId", mediaId, "state", params.State, err)
		return nil, err
	}

	if episode != nil {
		api.reportEpisodeProgress(ctx, *episode, params.PositionMs, params.State)
	}

	return newResponse(), nil
}

func reportPlaybackParams(r *http.Request) (scrobbler.ReportPlaybackParams, string, error) {
	p := req.Params(r)
	mediaId, err := p.String("mediaId")
	if err != nil {
		return scrobbler.ReportPlaybackParams{}, "", err
	}
	mediaType, err := p.String("mediaType")
	if err != nil {
		return scrobbler.ReportPlaybackParams{}, "", err
	}
	positionMs, err := p.Int64("positionMs")
	if err != nil {
		return scrobbler.ReportPlaybackParams{}, "", err
	}
	if positionMs < 0 {
		return scrobbler.ReportPlaybackParams{}, "", newError(responses.ErrorGeneric, "positionMs must be non-negative")
	}
	state, err := p.String("state")
	if err != nil {
		return scrobbler.ReportPlaybackParams{}, "", err
	}
	if !scrobbler.ValidStates[state] {
		return scrobbler.ReportPlaybackParams{}, "", newError(responses.ErrorGeneric, "Invalid state: %s", state)
	}
	playbackRate := p.Float64Or("playbackRate", 1.0)
	if math.IsNaN(playbackRate) || math.IsInf(playbackRate, 0) || playbackRate <= 0 {
		return scrobbler.ReportPlaybackParams{}, "", newError(responses.ErrorGeneric, "playbackRate must be a finite positive number")
	}
	return scrobbler.ReportPlaybackParams{
		MediaId:        mediaId,
		PositionMs:     positionMs,
		State:          state,
		PlaybackRate:   playbackRate,
		IgnoreScrobble: p.BoolOr("ignoreScrobble", false),
	}, mediaType, nil
}

// resolvePodcastEpisode returns the podcast episode behind a playback report
// when the report targets one, or nil for a regular library track.
func (api *Router) resolvePodcastEpisode(ctx context.Context, mediaId, mediaType string) (*capabilities.PodcastEpisode, error) {
	if mediaType != "podcast" && !strings.HasPrefix(mediaId, "ep-") {
		return nil, nil
	}
	if api.podcast == nil {
		return nil, newError(responses.ErrorDataNotFound, "data not found")
	}
	episode, err := api.podcast.GetEpisode(ctx, mediaId)
	if err != nil || episode == nil {
		return nil, newError(responses.ErrorDataNotFound, "data not found")
	}
	return episode, nil
}

// markEpisodePlayed records that the user finished a podcast episode. The
// plugin is the source of truth for the listen state, so a plugin without the
// set-episode-progress export simply keeps none.
func (api *Router) markEpisodePlayed(ctx context.Context, id string) {
	if api.podcast == nil {
		return
	}
	if err := api.podcast.SetEpisodeProgress(ctx, id, 0, true); err != nil {
		log.Debug(ctx, "Could not record the episode as played", "id", id, err)
	}
}

// reportEpisodeProgress turns a playback report for a podcast episode into the
// episode's listen state: the position while listening, and played once the
// user got as far as the scrobble threshold.
func (api *Router) reportEpisodeProgress(ctx context.Context, episode capabilities.PodcastEpisode, positionMs int64, state string) {
	switch state {
	case scrobbler.StatePlaying, scrobbler.StatePaused:
		if err := api.podcast.SetEpisodeProgress(ctx, episode.ID, positionMs, false); err != nil {
			log.Debug(ctx, "Could not record the episode position", "id", episode.ID, err)
		}
	case scrobbler.StateStopped:
		durationMs := int64(episode.Duration) * 1000
		threshold := min(durationMs*50/100, 240_000)
		played := positionMs >= threshold
		if err := api.podcast.SetEpisodeProgress(ctx, episode.ID, positionMs, played); err != nil {
			log.Debug(ctx, "Could not record the episode position", "id", episode.ID, err)
		}
	}
}
