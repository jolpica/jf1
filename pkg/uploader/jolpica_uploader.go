package uploader

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	maxRateLimitRetries   = 10
	defaultRateLimitDelay = 10 * time.Second
	maxRateLimitDelay     = 2 * time.Minute
)

// waitForRetry pauses before retrying a rate limited request. It is a variable so tests can skip the wait.
var waitForRetry = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type RequestResult struct {
	StatusCode   int
	RequestData  JolpicaUploadRequestPayload
	ResponseData JolpicaUploadResponsePayload
	ProcessedDir ProcessedDirectory

	Err error
}

func sendDataLoadRequests(ctx context.Context, dirLoadResultc <-chan DirectoryLoadResult, config UploadConfig, token string) <-chan RequestResult {
	requestResultc := make(chan RequestResult, 5)
	client := &http.Client{}

	maxConcurrentRequests := config.MaxConcurrentRequests
	reqSem := make(chan struct{}, maxConcurrentRequests)

	go func() {
		var wg sync.WaitGroup
		defer func() { wg.Wait(); close(requestResultc); close(reqSem) }()
		for result := range dirLoadResultc {
			wg.Add(1)
			go func(result DirectoryLoadResult) {
				defer wg.Done()
				if result.Err != nil {
					select {
					case requestResultc <- RequestResult{Err: result.Err}:
					case <-ctx.Done():
					}
					return
				}
				if config.OnlyUpdateUploaded {
					// Skip making requests and pass on the result directly
					requestResultc <- RequestResult{
						StatusCode:   0,
						RequestData:  JolpicaUploadRequestPayload{},
						ResponseData: JolpicaUploadResponsePayload{},
						ProcessedDir: *result.Result,
						Err:          nil,
					}
					return
				}
				makeDataLoadRequest(ctx, requestResultc, reqSem, client, result.Result, config, token)
			}(result)
		}
	}()

	return requestResultc
}

type JolpicaUploadRequestPayload struct {
	DryRun      bool             `json:"dry_run"`
	Description string           `json:"description"`
	Data        []map[string]any `json:"data"`
}
type JolpicaUploadResponsePayload struct {
	UpdatedCount int                                             `json:"updated_count"`
	CreatedCount int                                             `json:"created_count"`
	TotalCount   int                                             `json:"total_count"`
	Models       map[string]JolpicaUploadResponsePerModelPayload `json:"models"`

	Errors []map[string]any
}
type JolpicaUploadResponsePerModelPayload struct {
	UpdatedCount int   `json:"updated_count"`
	CreatedCount int   `json:"created_count"`
	Created      []int `json:"created"`
	Updated      []int `json:"updated"`
}

func makeDataLoadRequest(ctx context.Context, requestResultc chan RequestResult, reqSem chan struct{}, client *http.Client, processedDir *ProcessedDirectory, config UploadConfig, token string) {
	var requestResult RequestResult
	defer func() {
		select {
		case requestResultc <- requestResult:
		case <-ctx.Done():
		}
	}()

	payload := JolpicaUploadRequestPayload{
		DryRun:      config.DryRun,
		Description: processedDir.Description(),
		Data:        processedDir.Data,
	}

	var rsp *http.Response
	for attempt := 0; ; attempt++ {
		// The request body is consumed by each send, so build a fresh request per attempt.
		request, err := createJolpicaHttpRequest(payload, config, token)
		if err != nil {
			requestResult = RequestResult{Err: fmt.Errorf("error generating request (%s): %v", processedDir.Description(), err)}
			return
		}

		reqSem <- struct{}{}
		rsp, err = client.Do(request)
		<-reqSem

		if err != nil {
			requestResult = RequestResult{Err: fmt.Errorf("error sending request (%s): %v", processedDir.Description(), err)}
			return
		}
		if rsp.StatusCode != http.StatusTooManyRequests {
			break
		}

		io.Copy(io.Discard, rsp.Body)
		rsp.Body.Close()
		if attempt >= maxRateLimitRetries {
			requestResult = RequestResult{Err: fmt.Errorf("rate limited (429) after %d retries (%s)", maxRateLimitRetries, processedDir.Description())}
			return
		}

		delay := rateLimitDelay(rsp.Header.Get("Retry-After"))
		fmt.Printf("Rate limited (429), retrying in %v (%s)\n", delay, processedDir.Description())
		if err := waitForRetry(ctx, delay); err != nil {
			requestResult = RequestResult{Err: fmt.Errorf("stopped waiting to retry rate limited request (%s): %v", processedDir.Description(), err)}
			return
		}
	}
	defer rsp.Body.Close()

	if rsp.StatusCode >= 500 {
		requestResult = RequestResult{Err: fmt.Errorf("received non-200 response code (%d) (%s)", rsp.StatusCode, processedDir.Description())}
		return
	}

	body, err := io.ReadAll(rsp.Body)
	if err != nil {
		requestResult = RequestResult{Err: fmt.Errorf("error decoding response (%s): %v", processedDir.Description(), err)}
		return
	}

	var respData JolpicaUploadResponsePayload
	if err := json.Unmarshal(body, &respData); err != nil {
		requestResult = RequestResult{Err: fmt.Errorf("error unmarshalling response (%s): %v", processedDir.Description(), err)}
		return
	}

	requestResult = RequestResult{
		ProcessedDir: *processedDir,
		StatusCode:   rsp.StatusCode,
		RequestData:  payload,
		ResponseData: respData,
	}
}

func createJolpicaHttpRequest(payload JolpicaUploadRequestPayload, config UploadConfig, token string) (*http.Request, error) {
	url := fmt.Sprintf("%s/data/import/", config.BaseUrl)

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequest(http.MethodPut, url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return nil, err
	}
	request.Header = http.Header{
		// TODO: Pass in token as parameter
		"Authorization": []string{fmt.Sprintf("Token %s", token)},
		"Content-Type":  []string{"application/json"},
	}
	return request, nil
}

// rateLimitDelay reads a Retry-After header value, given either in seconds or as an HTTP date.
// Missing or invalid values use defaultRateLimitDelay, and the result is kept between 1s and maxRateLimitDelay.
func rateLimitDelay(retryAfter string) time.Duration {
	delay := defaultRateLimitDelay
	if seconds, err := strconv.Atoi(retryAfter); err == nil {
		delay = time.Duration(seconds) * time.Second
	} else if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay = time.Until(retryAt)
	}
	return min(max(delay, time.Second), maxRateLimitDelay)
}
