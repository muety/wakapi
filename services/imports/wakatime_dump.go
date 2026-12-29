package imports

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/duke-git/lancet/v2/slice"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/muety/wakapi/utils"

	"log/slog"

	"github.com/muety/artifex/v2"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	wakatime "github.com/muety/wakapi/models/compat/wakatime/v1"
)

// data example: https://github.com/muety/wakapi/issues/323#issuecomment-1627467052

type WakatimeDumpImporter struct {
	authHeader string
	httpClient *http.Client
	queue      *artifex.Dispatcher
}

func NewWakatimeDumpImporter(authHeader string) *WakatimeDumpImporter {
	return &WakatimeDumpImporter{
		authHeader: authHeader,
		httpClient: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return routeutils.ValidateWakatimeUrl(req.URL.String())
		}},
		queue: config.GetQueue(config.QueueImports),
	}
}

func (w *WakatimeDumpImporter) Import(user *models.User, minFrom time.Time, maxTo time.Time) (*ImportStream, error) {
	out := make(chan *models.Heartbeat)
	errOut := make(chan error, 1)
	slog.Info("running wakatime dump import for user", "userID", user.ID)

	finish := func(err error) {
		if err != nil {
			errOut <- err
		}
		close(out)
		close(errOut)
	}

	url := config.WakatimeApiUrl + config.WakatimeApiDataDumpUrl // this importer only works with wakatime currently, so no point in using user's custom wakatime api url
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewBuffer([]byte(`{ "type": "heartbeats", "email_when_finished": false }`)))
	res, err := raiseForStatus((&http.Client{Timeout: 10 * time.Second}).Do(w.withHeaders(req)))

	if err != nil && res != nil && res.StatusCode == http.StatusBadRequest {
		var datadumpError wakatime.DataDumpResultErrorModel
		if err := json.NewDecoder(res.Body).Decode(&datadumpError); err != nil {
			return nil, err
		}
		// in case of this error message, a dump had already been requested before and can simply be downloaded now
		// -> just keep going as usual (kick off poll loop), otherwise yield error
		// see https://github.com/muety/wakapi/issues/1026 about the wording / prefix check here
		if strings.Contains(datadumpError.Error, "Wait for your current export to") {
			slog.Info("failed to request new dump, because other non-expired dump already existing, using that one")
		} else {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	var readyPollTimer *artifex.DispatchTicker

	// callbacks
	checkDumpAvailable := func(user *models.User) (bool, *wakatime.DataDumpData, error) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		res, err := raiseForStatus((&http.Client{Timeout: 10 * time.Second}).Do(w.withHeaders(req)))
		if err != nil {
			return false, nil, err
		}

		var datadumpData wakatime.DataDumpViewModel
		if err := json.NewDecoder(res.Body).Decode(&datadumpData); err != nil {
			return false, nil, err
		}

		if dump, ok := slice.FindBy[*wakatime.DataDumpData](datadumpData.Data, func(i int, item *wakatime.DataDumpData) bool {
			return item.Type == "heartbeats"
		}); ok {
			return dump.Status == "Completed", dump, nil
		}
		return false, nil, errors.New("no dumps available")
	}

	onDumpFailed := func(err error, user *models.User) {
		config.Log().Error("fetching data dump for user failed", "userID", user.ID, "error", err)
		readyPollTimer.Stop()
		finish(err)
	}

	onDumpReady := func(dump *wakatime.DataDumpData, user *models.User, out chan *models.Heartbeat) {
		config.Log().Info("data dump for user is available for download", "userID", user.ID)
		readyPollTimer.Stop()

		var importErr error
		defer func() {
			finish(importErr)
		}()

		// download
		req, _ := http.NewRequest(http.MethodGet, dump.DownloadUrl, nil)
		res, err := utils.RaiseForStatus((&http.Client{Timeout: 5 * time.Minute}).Do(req))
		if err != nil {
			config.Log().Error("failed to download data dump", "url", dump.DownloadUrl, "error", err)
			importErr = err
			return
		}
		defer res.Body.Close()

		// spool to a temporary local file, so we don't have to keep the request open while processing the stream / running database inserts, etc.
		tempDumpFile, err := os.CreateTemp("", "wakapi-wakatime-dump-*.json")
		if err != nil {
			config.Log().Error("failed to create temporary data dump file", "userID", user.ID, "error", err)
			importErr = err
			return
		}
		defer func() {
			if err := tempDumpFile.Close(); err != nil {
				slog.Warn("failed to close temporary data dump file", "userID", user.ID, "error", err)
			}
			if err := os.Remove(tempDumpFile.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("failed to remove temporary data dump file", "userID", user.ID, "error", err)
			}
		}()

		bytesWritten, err := io.Copy(tempDumpFile, res.Body)
		if err != nil {
			config.Log().Error("failed to spool data dump for user", "userID", user.ID, "url", dump.DownloadUrl, "error", err)
			importErr = err
			return
		}
		slog.Info("fetched data dump for users in bytes", "userID", user.ID, "contentLength", res.ContentLength, "downloadedBytes", bytesWritten)

		if _, err := tempDumpFile.Seek(0, io.SeekStart); err != nil {
			config.Log().Error("failed to rewind temporary data dump file", "userID", user.ID, "error", err)
			importErr = err
			return
		}

		// fetch user agents and machine names
		var userAgents map[string]*wakatime.UserAgentEntry
		if userAgents, err = fetchUserAgents(config.WakatimeApiUrl, w.authHeader); err != nil {
			config.Log().Error("failed to fetch user agents while importing wakatime heartbeats", "userID", user.ID, "error", err)
			importErr = err
			return
		}
		var machinesNames map[string]*wakatime.MachineEntry
		if machinesNames, err = fetchMachineNames(config.WakatimeApiUrl, w.authHeader); err != nil {
			config.Log().Error("failed to fetch machine names while importing wakatime heartbeats", "userID", user.ID, "error", err)
			importErr = err
			return
		}

		// stream
		if err := streamDumpDays(tempDumpFile, func(d *wakatime.JsonExportDay) error {
			for _, h := range d.Heartbeats {
				hb := mapHeartbeat(h, userAgents, machinesNames, user)
				if hb.Time.T().Before(minFrom) || hb.Time.T().After(maxTo) {
					continue
				}
				out <- hb
			}
			return nil
		}); err != nil {
			config.Log().Error("failed to decode data dump for user", "userID", user.ID, "url", dump.DownloadUrl, "error", err)
			importErr = err
			return
		}
	}

	// start polling for dump to be ready
	readyPollTimer, err = w.queue.DispatchEvery(func() {
		u := *user
		ok, dump, err := checkDumpAvailable(&u)
		if err != nil {
			onDumpFailed(err, &u)
		} else if ok {
			slog.Info("waiting for data dump to become downloadable", "userID", u.ID, "dumpID", dump.Id, "percentComplete", dump.PercentComplete)
			onDumpReady(dump, &u, out)
		}
	}, 10*time.Second)

	if err != nil {
		close(out)
		close(errOut)
		return nil, err
	}

	return &ImportStream{Heartbeats: out, Errors: errOut}, nil
}

func (w *WakatimeDumpImporter) ImportAll(user *models.User) (*ImportStream, error) {
	return w.Import(user, config.BeginningOfWakatime(), time.Now())
}

func (w *WakatimeDumpImporter) withHeaders(req *http.Request) *http.Request {
	req.Header.Set("Authorization", w.authHeader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// workaround for https://github.com/muety/wakapi/issues/602
	// super weird behavior:
	// when keeping req.Close set to false (keep connection alive), we'll get an "unexpected EOF" error inside checkDumpAvailable(),
	// even though i can neither reproduce this error with curl, nor in a minimal, stand-alone go example (https://go.dev/play/p/HY_RLtTWnkk works totally fine)
	// even weirder: even when creating a whole new http.Client for every request, the issue keeps occuring
	// this used to be working in the past and suddenly broke at some point (change on wakatime's end?)
	req.Close = true
	return req
}

func streamDumpDays(r io.Reader, callback func(*wakatime.JsonExportDay) error) error {
	// stream day by day to prevent having to materialiize the entire (potentially gigabytes large) dump at once into memory, see https://github.com/muety/wakapi/issues/1030
	// inspired by https://pkg.go.dev/encoding/json#example-Decoder.Decode-Stream
	dec := json.NewDecoder(r)

	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return errors.New("expected top-level JSON object")
	}

	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}

		if key != "days" {
			// silently consume but ignore all keys we don't care about
			if err := skipJsonValue(dec); err != nil {
				return err
			}
			continue
		}

		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); !ok || delim != '[' {
			return errors.New("expected 'days' to be a JSON array")
		}

		for dec.More() {
			var day wakatime.JsonExportDay
			if err := dec.Decode(&day); err != nil {
				return err
			}
			if err := callback(&day); err != nil {
				return err
			}
		}

		tok, err = dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); !ok || delim != ']' {
			return errors.New("expected closing ']' for 'days'")
		}
	}

	tok, err = dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return errors.New("expected closing '}' for JSON object")
	}

	return nil
}

func skipJsonValue(dec *json.Decoder) error {
	// consumes the next json value (nested object or array) so caller can go on iterating over tokens until they get to the one they're interested ini
	tok, err := dec.Token()
	if err != nil {
		return err
	}

	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // neither an object nor an array, but just a plain literal -> consumed it, done here
	}

	switch delim {
	case '{':
		// an object -> consume everything until the end of the object (until reaching the closing token)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return err
			}
			if _, ok := keyToken.(string); !ok {
				return errors.New("expected JSON object key")
			}
			if err := skipJsonValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if end, ok := endTok.(json.Delim); !ok || end != '}' {
			return errors.New("expected closing '}' for JSON object")
		}
	case '[':
		// an object -> consume everything until the end of the array (until reaching the closing token)
		for dec.More() {
			if err := skipJsonValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if end, ok := endTok.(json.Delim); !ok || end != ']' {
			return errors.New("expected closing ']' for JSON array")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}

	return nil
}
