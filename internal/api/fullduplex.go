package api

// noteDuplex logs, once per server and at debug level, that a request whose
// body is passed through could not get full duplex (proxy/fullduplex.go):
// a writer in the chain without Unwrap. The request itself went on as
// before and is never failed for it.
func (s *Server) noteDuplex(err error) {
	if err == nil {
		return
	}
	s.duplexOnce.Do(func() {
		s.log.Debug("full duplex not available: a request body still arriving may be cut when the answer starts", "err", err)
	})
}
