package sports

import (
	"context"
	"fmt"
	"golang.org/x/net/html"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cyclingEvidence struct {
	Provider   string     `json:"provider"`
	ObservedAt time.Time  `json:"observedAt"`
	UpdatedAt  *time.Time `json:"updatedAt,omitempty"`
}
type cyclingResult struct {
	Bib         int    `json:"bib,omitempty"`
	Nationality string `json:"nationality,omitempty"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Team        string `json:"team,omitempty"`
	Rank        int    `json:"rank,omitempty"`
	Time        string `json:"time,omitempty"`
	Gap         string `json:"gap,omitempty"`
}
type cyclingResults struct {
	State  string          `json:"state"`
	Source cyclingEvidence `json:"source"`
	Data   []cyclingResult `json:"data,omitempty"`
	Reason string          `json:"reason,omitempty"`
}
type cyclingTeamResult struct {
	ID     string `json:"id"`
	TeamID string `json:"teamId"`
	Name   string `json:"name"`
	Rank   int    `json:"rank,omitempty"`
	Time   string `json:"time,omitempty"`
	Gap    string `json:"gap,omitempty"`
}
type cyclingTeamResults struct {
	State  string              `json:"state"`
	Source cyclingEvidence     `json:"source"`
	Data   []cyclingTeamResult `json:"data,omitempty"`
	Reason string              `json:"reason,omitempty"`
}
type CyclingStage struct {
	TeamResults                *cyclingTeamResults `json:"teamResults,omitempty"`
	RouteGuide                 *CyclingRouteGuide  `json:"routeGuide,omitempty"`
	Terrain                    string              `json:"terrain,omitempty"`
	ID                         string              `json:"id"`
	Name                       string              `json:"name"`
	Date                       string              `json:"date,omitempty"`
	Departure                  string              `json:"departure,omitempty"`
	Arrival                    string              `json:"arrival,omitempty"`
	Distance                   string              `json:"distance,omitempty"`
	Status                     string              `json:"status"`
	Results                    cyclingResults      `json:"results"`
	GeneralClassification      cyclingResults      `json:"generalClassification"`
	GeneralClassificationLabel string              `json:"generalClassificationLabel,omitempty"`
}
type CyclingRace struct {
	CalendarOnly   bool            `json:"calendarOnly,omitempty"`
	Country        string          `json:"country,omitempty"`
	Classification string          `json:"classification,omitempty"`
	ScheduleOnly   bool            `json:"scheduleOnly,omitempty"`
	RestDays       []string        `json:"restDays,omitempty"`
	RaceKind       string          `json:"raceKind"`
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Category       string          `json:"category"`
	StartDate      string          `json:"startDate,omitempty"`
	EndDate        string          `json:"endDate,omitempty"`
	Stages         []CyclingStage  `json:"stages"`
	Source         cyclingEvidence `json:"source"`
	SourceURL      string          `json:"sourceUrl"`
}
type CyclingCoverage struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}
type CyclingFeed struct {
	State    string            `json:"state"`
	Source   cyclingEvidence   `json:"source"`
	Data     []CyclingRace     `json:"data"`
	Reason   string            `json:"reason,omitempty"`
	Coverage []CyclingCoverage `json:"coverage"`
}
type cyclingCompetition struct {
	id, name, category, host string
	oneDay                   bool
}

var cyclingCompetitions = []cyclingCompetition{
	{"tour", "Tour de France", "men", "racecenter.letour.fr", false},
	{"vuelta", "La Vuelta", "men", "racecenter.lavuelta.es", false},
	{"tour-femmes", "Tour de France Femmes", "women", "racecenter.letourfemmes.fr", false},
	{"paris-nice", "Paris-Nice", "men", "racecenter.paris-nice.fr", false},
	{"vuelta-femenina", "La Vuelta Femenina", "women", "racecenter.lavueltafemenina.es", false},
	{"paris-roubaix", "Paris-Roubaix", "men", "racecenter.paris-roubaix.fr", true},
	{"paris-roubaix-femmes", "Paris-Roubaix Femmes", "women", "racecenter.paris-roubaix-femmes.fr", true},
	{"liege-bastogne-liege", "Liège-Bastogne-Liège", "men", "racecenter.liege-bastogne-liege.be", true},
	{"liege-bastogne-liege-femmes", "Liège-Bastogne-Liège Femmes", "women", "racecenter.liege-bastogne-liege-femmes.be", true},
	{"fleche-wallonne", "La Flèche Wallonne", "men", "racecenter.la-fleche-wallonne.be", true},
	{"fleche-wallonne-femmes", "La Flèche Wallonne Femmes", "women", "racecenter.la-fleche-wallonne-femmes.be", true},
	{"giro", "Giro d’Italia", "men", "www.giroditalia.it", false},
	{"cro-race", "CRO Race", "men", "crorace.com", false},
	{"road-worlds", "UCI Road World Championships", "unknown", "www.montreal2026.org", false},
}

type cyclingBoardCache struct {
	race    CyclingRace
	expires time.Time
	stale   bool
}
type cyclingStageCache struct {
	stage   CyclingStage
	expires time.Time
}
type cyclingCache struct {
	subscription cyclingSubscriptionCache
	mu           sync.Mutex
	detailMu     sync.Mutex
	boards       map[string]cyclingBoardCache
	stages       map[string]cyclingStageCache
	guides       map[string]cyclingGuideCache
}

type asoStage struct {
	Type      string  `json:"type"`
	ID        string  `json:"_id"`
	Stage     int     `json:"stage"`
	Date      string  `json:"date"`
	Length    float64 `json:"lengthDisplay"`
	Cancelled bool    `json:"isCancelled"`
	UpdatedAt int64   `json:"_updatedAt"`
	Departure struct {
		Label string `json:"label"`
	} `json:"departureCity"`
	Arrival struct {
		Label string `json:"label"`
	} `json:"arrivalCity"`
}
type asoRanking struct {
	Bib             int      `json:"bib"`
	Nationality     string   `json:"nationality"`
	ID              string   `json:"_id"`
	Bind            string   `json:"_bind"`
	Parent          string   `json:"_parent"`
	Type            string   `json:"type"`
	Types           []string `json:"types"`
	Checkpoint      string   `json:"$cp"`
	UpdatedAt       int64    `json:"_updatedAt"`
	Firstname       string   `json:"firstname"`
	Lastname        string   `json:"lastname"`
	Name            string   `json:"name"`
	Team            string   `json:"$team"`
	CheckpointTypes []struct {
		Type string `json:"type"`
		Code string `json:"code"`
	} `json:"checkpointTypes"`
	Rankings []struct {
		Position int      `json:"position"`
		Absolute *float64 `json:"absolute"`
		Relative *float64 `json:"relative"`
		Rider    string   `json:"$rider"`
	} `json:"rankings"`
}

func cyclingSource(now time.Time, updated int64) cyclingEvidence {
	e := cyclingEvidence{Provider: "ASO race center", ObservedAt: now}
	if updated > 0 {
		t := time.UnixMilli(updated)
		e.UpdatedAt = &t
	}
	return e
}
func cyclingPending(e cyclingEvidence, reason string) cyclingResults {
	return cyclingResults{State: "pending", Source: e, Reason: reason}
}
func normalizeCyclingSchedule(raw []asoStage, c cyclingCompetition, year int, now time.Time) CyclingRace {
	race := CyclingRace{RaceKind: "stage-race", ID: fmt.Sprintf("aso:%s:%d", c.id, year), Name: c.name, Category: c.category, Stages: []CyclingStage{}, Source: cyclingSource(now, 0), SourceURL: "https://" + c.host + "/en/"}
	if c.oneDay {
		race.RaceKind = "one-day"
	}
	sort.SliceStable(raw, func(i, j int) bool { return raw[i].Stage < raw[j].Stage })
	seen := map[int]bool{}
	latest := int64(0)
	for _, item := range raw {
		if item.Stage < 1 || item.Stage > 40 || item.ID == "" || len(item.Date) < 10 || seen[item.Stage] {
			continue
		}
		date := item.Date[:10]
		if _, err := time.Parse("2006-01-02", date); err != nil || !strings.HasPrefix(date, strconv.Itoa(year)+"-") {
			continue
		}
		seen[item.Stage] = true
		e := cyclingSource(now, item.UpdatedAt)
		terrain := map[string]string{"PLN": "Flat", "VAL": "Hilly", "HMG": "Mountain", "PAS": "Individual time trial", "EQU": "Team time trial", "REP": "Rest day"}[item.Type]
		stage := CyclingStage{Terrain: terrain, ID: race.ID + ":" + strconv.Itoa(item.Stage), Name: fmt.Sprintf("Stage %d", item.Stage), Date: date, Departure: item.Departure.Label, Arrival: item.Arrival.Label, Status: "unknown", Results: cyclingPending(e, "Select this stage to load published results."), GeneralClassification: cyclingPending(e, "Select this stage to load the overall classification."), GeneralClassificationLabel: fmt.Sprintf("After stage %d", item.Stage)}
		if site, ok := asoGuideSites[c.id]; ok {
			stage.RouteGuide = &CyclingRouteGuide{State: "pending", Source: e, SourceURL: fmt.Sprintf("https://%s/en/stage-%d", site.host, item.Stage)}
		}
		if c.oneDay {
			stage.Name = "Race"
			markCyclingOneDay(&stage)
		}
		if item.Cancelled {
			stage.Status = "cancelled"
		} else if date > now.UTC().Format("2006-01-02") {
			stage.Status = "scheduled"
		}
		if item.Length > 0 && item.Length < 1000 {
			stage.Distance = strconv.FormatFloat(item.Length, 'f', -1, 64) + " km"
		}
		if item.UpdatedAt > latest {
			latest = item.UpdatedAt
		}
		race.Stages = append(race.Stages, stage)
	}
	if len(race.Stages) > 0 {
		race.StartDate = race.Stages[0].Date
		race.EndDate = race.Stages[len(race.Stages)-1].Date
	}
	race.Source = cyclingSource(now, latest)
	return race
}
func cyclingLeagueID(id string) string {
	if id == "cro-race" {
		return "cro:cro-race"
	}
	if id == "road-worlds" {
		return "uci:road-worlds"
	}
	if id == "giro" {
		return "rcs:" + id
	}
	return "aso:" + id
}

func (s *Service) enabledCyclingCompetitions() []cyclingCompetition {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// A zero-value service is used by provider tests; production initializes its league list.
	if s.leagues == nil {
		return cyclingCompetitions
	}
	enabled := map[string]bool{}
	for _, league := range s.leagues {
		enabled[league.ID] = true
	}
	out := []cyclingCompetition{}
	for _, competition := range cyclingCompetitions {
		if enabled[cyclingLeagueID(competition.id)] {
			out = append(out, competition)
		}
	}
	return out
}

func (s *Service) GetCycling(ctx context.Context) CyclingFeed {
	competitions := s.enabledCyclingCompetitions()
	now := time.Now()
	year := now.UTC().Year()
	cache := &s.cycling
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.boards == nil {
		cache.boards = map[string]cyclingBoardCache{}
	}
	feed := CyclingFeed{State: "available", Source: cyclingEvidence{Provider: "Cycling organizers", ObservedAt: now}, Data: []CyclingRace{}, Coverage: []CyclingCoverage{}}
	// A single board request has one shared network budget. Slow providers cannot
	// turn multiple feeds into sequential timeouts. Workers update disjoint
	// result slots; the cache is committed only after they finish.
	requestCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	boards := make([]cyclingBoardCache, len(competitions))
	var workers sync.WaitGroup
	slots := make(chan struct{}, 4)
	var subscription cyclingSubscriptionCache
	if len(competitions) > 0 {
		workers.Add(1)
		slots <- struct{}{}
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			subscription = s.cyclingSubscription(requestCtx, year, now)
		}()
	}
	for i, c := range competitions {
		key := fmt.Sprintf("%s:%d", c.id, year)
		old, exists := cache.boards[key]
		boards[i] = old
		if exists && now.Before(old.expires) {
			continue
		}
		// Local, verified calendars must not wait behind remote provider timeouts.
		if c.id == "cro-race" || c.id == "road-worlds" {
			race, err := publishedCyclingRace(c.id, year, now)
			if err == nil {
				old = cyclingBoardCache{race: race, expires: now.Add(5 * time.Minute)}
			} else {
				old.stale = true
				old.expires = now.Add(30 * time.Second)
			}
			boards[i] = old
			continue
		}
		workers.Add(1)
		go func(i int, c cyclingCompetition, old cyclingBoardCache) {
			defer workers.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-requestCtx.Done():
				old.stale = true
				old.expires = now.Add(30 * time.Second)
				boards[i] = old
				return
			}
			providerCtx, providerCancel := context.WithTimeout(requestCtx, 6*time.Second)
			var race CyclingRace
			var err error
			if c.id == "giro" {
				var doc *html.Node
				doc, err = s.giroHTML(providerCtx, "the-route/")
				if err == nil {
					race, err = normalizeGiroSchedule(doc, year, now)
				}
			} else {
				var raw []asoStage
				err = s.racingJSON(providerCtx, fmt.Sprintf("https://%s/api/stage-%d", c.host, year), &raw)
				if err == nil {
					race = normalizeCyclingSchedule(raw, c, year, now)
				}
			}
			providerCancel()
			if err == nil {
				if len(race.Stages) == 0 {
					err = fmt.Errorf("no valid stages")
				} else {
					old = cyclingBoardCache{race: race, expires: now.Add(5 * time.Minute)}
				}
			}

			if err != nil {
				old.stale = true
				old.expires = now.Add(30 * time.Second)
			}
			boards[i] = old
		}(i, c, old)
	}
	workers.Wait()
	for i, c := range competitions {
		old := boards[i]
		cache.boards[fmt.Sprintf("%s:%d", c.id, year)] = old
		state := "available"
		if old.stale {
			state = "stale"
			feed.State = "stale"
		}
		if old.race.ID == "" {
			state = "unavailable"
		} else {
			feed.Data = append(feed.Data, old.race)
		}
		feed.Coverage = append(feed.Coverage, CyclingCoverage{ID: c.id, Name: c.name, State: state})
	}
	if len(competitions) > 0 {
		cache.subscription = subscription
		mergeCyclingSubscription(&feed, subscription, competitions, year)
	}
	if len(feed.Data) == 0 {
		feed.State = "unavailable"
		feed.Reason = "Cycling race schedules could not be reached."
		if len(competitions) == 0 {
			feed.Reason = "Cycling is disabled in server league availability."
		}
	}
	// Retain current-season cache entries only.
	for key := range cache.boards {
		if !strings.HasSuffix(key, ":"+strconv.Itoa(year)) {
			delete(cache.boards, key)
		}
	}
	return feed
}
func markCyclingOneDay(stage *CyclingStage) {
	stage.GeneralClassification = cyclingResults{State: "unavailable", Source: stage.Results.Source, Reason: "This one-day race has no overall stage classification."}
	stage.GeneralClassificationLabel = ""
}
func cyclingTime(ms *float64, gap bool) string {
	if ms == nil || *ms < 0 || math.IsNaN(*ms) || math.IsInf(*ms, 0) || *ms > 1e12 || (!gap && *ms == 0) {
		return ""
	}
	seconds := int64(*ms / 1000)
	h := seconds / 3600
	m := (seconds % 3600) / 60
	sec := seconds % 60
	value := fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	if gap {
		if h == 0 {
			value = fmt.Sprintf("%d:%02d", m, sec)
		}
		value = "+" + value
	}
	if remainder := int64(*ms) % 1000; remainder != 0 {
		value += fmt.Sprintf(".%03d", remainder)
	}
	return value
}
