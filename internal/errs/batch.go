package errs

type BatchStopped struct {
	Err error
}

func (failure *BatchStopped) Error() string { return failure.Err.Error() }
func (failure *BatchStopped) Unwrap() error { return failure.Err }

type BatchNotSent struct {
	Err error
}

func (failure *BatchNotSent) Error() string       { return failure.Err.Error() }
func (failure *BatchNotSent) Unwrap() error       { return failure.Err }
func (failure *BatchNotSent) BatchStatus() string { return "not_sent" }
