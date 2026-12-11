//go:build !faker

package usecase

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	coreModels "github.com/monitoror/monitoror/models"
	"github.com/monitoror/monitoror/monitorables/http/api"
	"github.com/monitoror/monitoror/monitorables/http/api/models"
	"github.com/monitoror/monitoror/pkg/humanize"

	xml2json "github.com/basgys/goxml2json"
	"github.com/ghodss/yaml"
	"github.com/jsdidierlaurent/echo-middleware/cache"
	uuid "github.com/satori/go.uuid"
)

type (
	httpUsecase struct {
		repository api.Repository
		// Used to keep cache keys separate between variants
		repositoryUID string

		// store used for caching request on same url
		store           cache.Store
		cacheExpiration int
	}
)

var (
	KeySplitterRegex  = regexp.MustCompile(`"[^"]*"|[^.]+`)
	ArrayKeyPartRegex = regexp.MustCompile(`^\[(\d*|-\d+)]$`)
)

func NewHTTPUsecase(repository api.Repository, store cache.Store, cacheExpiration int) api.Usecase {
	return &httpUsecase{repository, uuid.NewV4().String(), store, cacheExpiration}
}

func (hu *httpUsecase) HTTPStatus(params *models.HTTPStatusParams) (*coreModels.Tile, error) {
	return hu.httpAll(api.HTTPStatusTileType, params)
}

func (hu *httpUsecase) HTTPRaw(params *models.HTTPRawParams) (*coreModels.Tile, error) {
	return hu.httpAll(api.HTTPRawTileType, params)
}

func (hu *httpUsecase) HTTPFormatted(params *models.HTTPFormattedParams) (*coreModels.Tile, error) {
	return hu.httpAll(api.HTTPFormattedTileType, params)
}

// httpAll handle all http usecase by checking if params match interfaces listed in coreModels.params
func (hu *httpUsecase) httpAll(tileType coreModels.TileType, params models.GenericParamsProvider) (*coreModels.Tile, error) {
	tile := coreModels.NewTile(tileType)
	tile.Label = params.GetURL()
	tile.Status = coreModels.SuccessStatus

	// Download page
	response, err := hu.get(params.GetURL())
	if err != nil {
		return nil, &coreModels.MonitororError{Err: err, Tile: tile, Message: fmt.Sprintf("unable to get %s", params.GetURL())}
	}

	// Check Status Code
	if !checkStatusCode(params, response.StatusCode) {
		tile.Status = coreModels.FailedStatus
		tile.Message = fmt.Sprintf("status code %d", response.StatusCode)
		return tile, nil
	}

	if tileType == api.HTTPStatusTileType {
		return tile, nil
	}

	// Unmarshal page
	var content string
	var match bool

	if formattedParamsProvider, ok := params.(models.FormattedParamsProvider); ok {
		// Convert XML to JSON if Format == XML
		if formattedParamsProvider.GetFormat() == models.XMLFormat {
			buffer, err := xml2json.Convert(bytes.NewReader(response.Body))
			if err != nil || strings.TrimSuffix(buffer.String(), "\n") == `""` {
				tile.Status = coreModels.FailedStatus
				tile.Message = "unable to convert xml to json"
				return tile, nil
			}
			response.Body = buffer.Bytes()
		}

		// Select Unmarshaller
		var unmarshaller func(data []byte, v interface{}) error
		if formattedParamsProvider.GetFormat() == models.JSONFormat ||
			formattedParamsProvider.GetFormat() == models.XMLFormat {
			unmarshaller = json.Unmarshal
		} else {
			unmarshaller = yaml.Unmarshal
		}

		var data interface{}
		err := unmarshaller(response.Body, &data)
		if err != nil {
			tile.Status = coreModels.FailedStatus
			tile.Message = "unable to unmarshal content"
			return tile, nil
		}

		// Lookup a key
		if match, content = lookupKey(formattedParamsProvider, data); !match {
			tile.Status = coreModels.FailedStatus
			tile.Message = fmt.Sprintf(`unable to lookup for key %q`, formattedParamsProvider.GetKey())
			return tile, nil
		}
	} else {
		content = string(response.Body)
	}

	// Match regex
	if regexParamsProvider, ok := params.(models.RegexParamsProvider); ok {
		match, matchedContent := matchRegex(regexParamsProvider, content)
		if match {
			content = matchedContent
		} else {
			tile.Status = coreModels.FailedStatus
		}
	}

	if content != "" {
		if _, err := strconv.ParseFloat(content, 64); err == nil {
			tile.WithMetrics(coreModels.NumberUnit)
		} else {
			tile.WithMetrics(coreModels.RawUnit)
		}
		tile.Metrics.Values = []string{content}
	}

	return tile, nil
}

// Adding cache to Repository.Get
func (hu *httpUsecase) get(url string) (*models.Response, error) {
	response := &models.Response{}

	// Lookup in cache
	key := fmt.Sprintf("%s:%s-%s", coreModels.UpstreamStoreKeyPrefix, hu.repositoryUID, url)
	if err := hu.store.Get(key, response); err == nil {
		// Cache found, return
		return response, nil
	}

	// Download page
	response, err := hu.repository.Get(url)
	if err != nil {
		return nil, err
	}

	// Adding result in store
	_ = hu.store.Set(key, *response, time.Millisecond*time.Duration(hu.cacheExpiration))

	return response, nil
}

// checkStatusCode check if status code is between min / max
// if min/max are empty, use default value
func checkStatusCode(params models.GenericParamsProvider, code int) bool {
	min, max := params.GetStatusCodes()
	return min <= code && code <= max
}

// matchRegex check if string match regex, if the regex match, try to extract first group
func matchRegex(params models.RegexParamsProvider, str string) (bool, string) {
	regex := params.GetRegexp()
	if regex == nil {
		return true, str
	}

	if !regex.MatchString(str) {
		return false, ""
	}

	substrings := regex.FindStringSubmatch(str)
	if len(substrings) == 1 {
		return true, str
	}

	return true, substrings[1]
}

// extractValue extract value from interface{} (json/yaml/...)
// the key is in doted format like this ".bloc1."bloc.2".[2].value"
func lookupKey(params models.FormattedParamsProvider, data interface{}) (bool, string) {
	// split key
	matchedString := KeySplitterRegex.FindAllStringSubmatch(params.GetKey(), -1)

	for _, part := range matchedString {
		keyPart := part[0]

		// Lookup for array
		r := ArrayKeyPartRegex.FindStringSubmatch(keyPart)
		if len(r) == 2 {
			arrayIndex, _ := strconv.Atoi(r[1])
			if array, ok := data.([]interface{}); ok {
				if arrayIndex < 0 {
					arrayIndex += len(array)
				}
				if arrayIndex >= 0 && arrayIndex < len(array) {
					data = array[arrayIndex]
					continue
				}
			}
			// If array didn't match, test with map
		}

		// Lookup for map
		keyPart = strings.ReplaceAll(keyPart, `"`, ``)

		// map[string]interface{} => JSON Style
		if m, ok := data.(map[string]interface{}); ok {
			// Check if keyPart is in map
			if value, ok := m[keyPart]; ok {
				data = value
				continue
			}
		}
		// map[interface{}]interface{} => YAML Style
		if m, ok := data.(map[interface{}]interface{}); ok {
			// Check if keyPart is in map
			if value, ok := m[keyPart]; ok {
				data = value
				continue
			}
		}

		return false, ""
	}

	return true, humanize.Interface(data)
}
