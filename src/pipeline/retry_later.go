package pipeline

import (
	"fmt"
	"time"
)

const DefaultRetryLaterDelay = 5 * time.Minute

// retryLaterPrefix 已写入历史数据库，用于识别稍后重试记录，不能随意修改。
const retryLaterPrefix = "retry later"

type RetryLaterError struct {
	Err   error
	Delay time.Duration
}

func NewRetryLaterError(err error, delay time.Duration) *RetryLaterError {
	if delay <= 0 {
		delay = DefaultRetryLaterDelay
	}
	return &RetryLaterError{Err: err, Delay: delay}
}

func (e *RetryLaterError) Error() string {
	if e == nil || e.Err == nil {
		return retryLaterPrefix
	}
	return fmt.Sprintf(retryLaterPrefix+" after %s: %s", e.Delay, e.Err)
}

func (e *RetryLaterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
