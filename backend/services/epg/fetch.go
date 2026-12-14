package epg

import (
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/netproxy"
	"novastream/models"

	"golang.org/x/net/html/charset"
)

// fetchXtreamEPG fetches EPG data from the Xtream Codes xmltv.php endpoint.
func (s *Service) fetchXtreamEPG(ctx context.Context, settings *config.Settings, schedule *models.EPGSchedule) error {
	host := strings.TrimRight(settings.Live.XtreamHost, "/")
	username := settings.Live.XtreamUsername
	password := settings.Live.XtreamPassword

	epgURL := fmt.Sprintf("%s/xmltv.php?username=%s&password=%s",
		host, url.QueryEscape(username), url.QueryEscape(password))

	return s.fetchXMLTVWithProxyAndUserAgents(ctx, epgURL, settings.Live.ProxyURL, schedule, xtreamUserAgents)
}

func (s *Service) fetchXMLTVWithProxy(ctx context.Context, xmltvURL, proxyURL string, schedule *models.EPGSchedule) error {
	return s.fetchXMLTVWithProxyAndUserAgents(ctx, xmltvURL, proxyURL, schedule, nil)
}

// Keep the existing error text while letting native guide providers decide
// whether an HTTP response warrants a bounded authentication retry.
type epgHTTPStatusError struct {
	StatusCode int
}

func (e *epgHTTPStatusError) Error() string {
	return fmt.Sprintf("EPG fetch returned status %d", e.StatusCode)
}

func (s *Service) fetchXMLTVWithProxyAndUserAgents(ctx context.Context, xmltvURL, proxyURL string, schedule *models.EPGSchedule, userAgents []string) error {
	started := time.Now()
	hostLabel := xmltvHostLabel(xmltvURL)
	proxyConfigured := strings.TrimSpace(proxyURL) != ""
	log.Printf("[epg] XMLTV HTTP request start host=%q proxyConfigured=%v", hostLabel, proxyConfigured)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, xmltvURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	// Add Accept-Encoding for gzip
	req.Header.Set("Accept-Encoding", "gzip")
	if s.xmltvUserAgent != "" {
		req.Header.Set("User-Agent", s.xmltvUserAgent)
	}

	client := s.httpClient(proxyURL)
	var resp *http.Response
	if len(userAgents) > 0 {
		resp, _, err = doXtreamRequestWithUserAgents(req, client, userAgents)
	} else {
		resp, err = client.Do(req)
	}
	if err != nil {
		log.Printf("[epg] XMLTV HTTP request failed host=%q elapsed=%s", hostLabel, time.Since(started).Round(time.Millisecond))
		return errors.New("EPG HTTP request failed (connection, timeout, or redirect error)")
	}
	defer resp.Body.Close()

	log.Printf("[epg] XMLTV HTTP response host=%q status=%d contentLength=%d encoding=%q elapsed=%s",
		hostLabel,
		resp.StatusCode,
		resp.ContentLength,
		resp.Header.Get("Content-Encoding"),
		time.Since(started).Round(time.Millisecond),
	)

	if resp.StatusCode != http.StatusOK {
		return &epgHTTPStatusError{StatusCode: resp.StatusCode}
	}

	// Handle gzip compression
	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" || strings.HasSuffix(xmltvURL, ".gz") {
		log.Printf("[epg] XMLTV gzip decode start host=%q elapsed=%s", hostLabel, time.Since(started).Round(time.Millisecond))
		gzReader, err := gzip.NewReader(resp.Body)
		if err != nil {
			return fmt.Errorf("decompress gzip: %w", err)
		}
		defer gzReader.Close()
		reader = gzReader
	}

	// Limit reader size
	limited := &io.LimitedReader{R: reader, N: maxEPGFileSize + 1}

	if err := s.parseXMLTV(limited, schedule); err != nil {
		if limited.N <= 0 {
			err = fmt.Errorf("guide exceeds %d MB uncompressed size limit: %w", maxEPGFileSize/(1024*1024), err)
		}
		log.Printf("[epg] XMLTV parse failed host=%q elapsed=%s error=%v", hostLabel, time.Since(started).Round(time.Millisecond), err)
		return err
	}
	log.Printf("[epg] XMLTV parse finished host=%q elapsed=%s", hostLabel, time.Since(started).Round(time.Millisecond))
	return nil
}

func xmltvHostLabel(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "invalid-url"
	}
	return u.Host
}

func (s *Service) httpClient(proxyURL string) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return s.client
	}
	client, err := netproxy.NewHTTPClient(defaultHTTPTimeout, proxyURL)
	if err != nil {
		log.Printf("[epg] invalid proxy URL %q: %v", proxyURL, err)
		return s.client
	}
	return apiusage.TrackClient(client, "Live TV", "EPG fetch")
}

type xmltvChannel struct {
	ID          string      `xml:"id,attr"`
	DisplayName []xmltvLang `xml:"display-name"`
	Icon        []xmltvIcon `xml:"icon"`
}

type xmltvProgramme struct {
	Start    string         `xml:"start,attr"`
	Stop     string         `xml:"stop,attr"`
	Channel  string         `xml:"channel,attr"`
	Title    []xmltvLang    `xml:"title"`
	SubTitle []xmltvLang    `xml:"sub-title"`
	Desc     []xmltvLang    `xml:"desc"`
	Date     string         `xml:"date"`
	Category []xmltvLang    `xml:"category"`
	EpNum    []xmltvEpisode `xml:"episode-num"`
	Icon     []xmltvIcon    `xml:"icon"`
	Rating   []xmltvRating  `xml:"rating"`
	// Presence-only airing flags (<new/>, <premiere>, <live/>, <previously-shown>).
	New             *struct{} `xml:"new"`
	Premiere        *struct{} `xml:"premiere"`
	Live            *struct{} `xml:"live"`
	PreviouslyShown *struct{} `xml:"previously-shown"`
}

type xmltvLang struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

type xmltvIcon struct {
	Src string `xml:"src,attr"`
}

type xmltvEpisode struct {
	System string `xml:"system,attr"`
	Value  string `xml:",chardata"`
}

type xmltvRating struct {
	System string    `xml:"system,attr"`
	Value  xmltvLang `xml:"value"`
}

// parseXMLTV parses XMLTV data using streaming XML parser.
func (s *Service) parseXMLTV(reader io.Reader, schedule *models.EPGSchedule) error {
	decoder := xml.NewDecoder(reader)
	// Guides in ISO-8859-1/windows-1252 are common; real-world feeds also carry bare '&'
	// and HTML entities that must not abort the rest of the file.
	decoder.CharsetReader = charset.NewReaderLabel
	decoder.Strict = false
	decoder.Entity = xml.HTMLEntity
	started := time.Now()
	channelCount := 0
	programCount := 0
	invalidTimeCount := 0

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("parse XML: %w", err)
		}

		if se, ok := token.(xml.StartElement); ok {
			switch se.Name.Local {
			case "channel":
				var ch xmltvChannel
				if err := decoder.DecodeElement(&ch, &se); err != nil {
					log.Printf("[epg] error parsing channel: %v", err)
					continue
				}
				// Normalize channel ID to lowercase to merge duplicates
				normalizedID := strings.ToLower(ch.ID)
				epgChannel := models.EPGChannel{
					ID:   normalizedID,
					Name: getFirstLangValue(ch.DisplayName),
				}
				for _, name := range ch.DisplayName {
					if strings.TrimSpace(name.Value) != "" {
						epgChannel.Aliases = append(epgChannel.Aliases, name.Value)
					}
				}
				if len(ch.Icon) > 0 {
					epgChannel.Icon = ch.Icon[0].Src
				}
				schedule.Channels[normalizedID] = epgChannel
				channelCount++

			case "programme":
				var prog xmltvProgramme
				if err := decoder.DecodeElement(&prog, &se); err != nil {
					log.Printf("[epg] error parsing programme: %v", err)
					continue
				}

				start, err := parseXMLTVTime(prog.Start)
				if err != nil {
					invalidTimeCount++
					if s.xmltvInvalidTimes != nil {
						s.xmltvInvalidTimes[strings.ToLower(prog.Channel)]++
					}
					continue
				}
				stop, err := parseXMLTVTime(prog.Stop)
				if err != nil {
					invalidTimeCount++
					if s.xmltvInvalidTimes != nil {
						s.xmltvInvalidTimes[strings.ToLower(prog.Channel)]++
					}
					continue
				}

				if !stop.After(start) {
					invalidTimeCount++
					continue
				}

				// Normalize channel ID to lowercase to merge duplicates
				normalizedChannelID := strings.ToLower(prog.Channel)
				epgProgram := models.EPGProgram{
					ChannelID:   normalizedChannelID,
					Title:       getFirstLangValue(prog.Title),
					Description: getFirstLangValue(prog.Desc),
					SubTitle:    getFirstLangValue(prog.SubTitle),
					Year:        xmltvYear(prog.Date),
					Start:       start,
					Stop:        stop,
				}

				// Parse categories
				for _, cat := range prog.Category {
					if cat.Value != "" {
						epgProgram.Categories = append(epgProgram.Categories, cat.Value)
					}
				}

				// Parse episode number
				for _, ep := range prog.EpNum {
					if ep.System == "onscreen" && ep.Value != "" {
						epgProgram.Episode = ep.Value
						break
					}
					if ep.System == "xmltv_ns" && ep.Value != "" {
						epgProgram.Episode = parseXMLTVNSEpisode(ep.Value)
					}
				}

				// Parse icon
				if len(prog.Icon) > 0 {
					epgProgram.Icon = prog.Icon[0].Src
				}

				// Parse rating
				if len(prog.Rating) > 0 {
					epgProgram.Rating = prog.Rating[0].Value.Value
				}

				epgProgram.New = prog.New != nil || prog.Premiere != nil || prog.Live != nil
				epgProgram.PreviouslyShown = prog.PreviouslyShown != nil
				epgProgram.NewTag = prog.New != nil
				epgProgram.Premiere = prog.Premiere != nil
				epgProgram.Live = prog.Live != nil

				schedule.Programs[normalizedChannelID] = append(schedule.Programs[normalizedChannelID], epgProgram)
				programCount++
			}
		}
	}

	// Sort programs by start time for each channel
	for channelID := range schedule.Programs {
		sort.Slice(schedule.Programs[channelID], func(i, j int) bool {
			return schedule.Programs[channelID][i].Start.Before(schedule.Programs[channelID][j].Start)
		})
	}

	log.Printf("[epg] XMLTV parser summary channels=%d programmes=%d invalidTimes=%d elapsed=%s",
		channelCount,
		programCount,
		invalidTimeCount,
		time.Since(started).Round(time.Millisecond),
	)

	return nil
}

// getFirstLangValue returns the first non-empty value from a slice of lang values.
func getFirstLangValue(values []xmltvLang) string {
	for _, v := range values {
		if v.Value != "" {
			return strings.TrimSpace(v.Value)
		}
	}
	return ""
}

func parseXMLTVTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	matches := xmltvTimeRegex.FindStringSubmatch(s)
	if matches == nil {
		return time.Time{}, fmt.Errorf("invalid XMLTV time format: %s", s)
	}

	dateStr := matches[1]
	tzStr := matches[2]

	var loc *time.Location = time.UTC
	if tzStr != "" {
		// Parse timezone offset
		sign := 1
		if tzStr[0] == '-' {
			sign = -1
		}
		hours := 0
		minutes := 0
		fmt.Sscanf(tzStr[1:], "%02d%02d", &hours, &minutes)
		offset := sign * (hours*3600 + minutes*60)
		loc = time.FixedZone(tzStr, offset)
	}

	layout := "20060102150405"
	if len(dateStr) == 12 {
		layout = "200601021504"
	}
	t, err := time.ParseInLocation(layout, dateStr, loc)
	if err != nil {
		return time.Time{}, err
	}

	return t.UTC(), nil
}

// xmltvYear reads the year from an XMLTV <date> (YYYY, YYYYMM, YYYYMMDD...).
func xmltvYear(raw string) int {
	raw = strings.TrimSpace(raw)
	if len(raw) < 4 {
		return 0
	}
	year, err := strconv.Atoi(raw[:4])
	if err != nil || year < 1900 || year > 2200 {
		return 0
	}
	return year
}

// parseXMLTVNSEpisode parses xmltv_ns episode format (season.episode.part) to human readable.
func parseXMLTVNSEpisode(s string) string {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return s
	}

	season := 0
	episode := 0

	// Parse season (0-based in xmltv_ns)
	if parts[0] != "" {
		fmt.Sscanf(parts[0], "%d", &season)
		season++ // Convert from 0-based
	}

	// Parse episode (may have / for multi-part)
	if parts[1] != "" {
		epParts := strings.Split(parts[1], "/")
		fmt.Sscanf(epParts[0], "%d", &episode)
		episode++ // Convert from 0-based
	}

	if season > 0 && episode > 0 {
		return fmt.Sprintf("S%02dE%02d", season, episode)
	} else if episode > 0 {
		return fmt.Sprintf("E%02d", episode)
	}

	return s
}
