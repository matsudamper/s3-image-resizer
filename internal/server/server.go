package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/matsudamper/s3-image-resizer/internal/auth"
	"github.com/matsudamper/s3-image-resizer/internal/config"
	"github.com/matsudamper/s3-image-resizer/internal/image"
	"github.com/matsudamper/s3-image-resizer/internal/storage"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("github.com/matsudamper/s3-image-resizer/internal/server")

const (
	maxRequestBodyBytes = 16 * 1024
	maxKeyLength        = 1024
	defaultQuality      = 80
)

type ObjectRef struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
}

type ResizeOptions struct {
	ShortSide     int   `json:"shortSide"`
	MaxLongSide   int   `json:"maxLongSide"`
	OnlyScaleDown *bool `json:"onlyScaleDown"`
}

type OutputOptions struct {
	Format  string `json:"format"`
	Quality int    `json:"quality"`
}

type ResizeRequest struct {
	Source      ObjectRef     `json:"source"`
	Destination ObjectRef     `json:"destination"`
	Resize      ResizeOptions `json:"resize"`
	Output      OutputOptions `json:"output"`
}

type RenderObjectRequest struct {
	Source ObjectRef     `json:"source"`
	Resize ResizeOptions `json:"resize"`
	Output OutputOptions `json:"output"`
}

type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.code + ": " + e.message }

func newAPIError(status int, code, message string) *apiError {
	return &apiError{status: status, code: code, message: message}
}

type Server struct {
	cfg      config.Config
	verifier *auth.Verifier
	storage  *storage.Client
	sem      chan struct{}
	logger   *slog.Logger
}

func New(cfg config.Config, verifier *auth.Verifier, store *storage.Client, logger *slog.Logger) *Server {
	return &Server{
		cfg:      cfg,
		verifier: verifier,
		storage:  store,
		sem:      make(chan struct{}, cfg.MaxConcurrency),
		logger:   logger,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/resize", s.handleResize)
	mux.HandleFunc("POST /v1/render/s3", s.handleRender(s.renderObject))
	mux.HandleFunc("POST /v1/render/body", s.handleRender(s.renderBody))
	return mux
}

func (s *Server) handleResize(w http.ResponseWriter, r *http.Request) {
	if err := s.resize(r); err != nil {
		s.respondError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRender(render func(http.ResponseWriter, *http.Request) ([]byte, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		output, err := render(w, r)
		if err != nil {
			s.respondError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "image/webp")
		w.Header().Set("Content-Length", strconv.Itoa(len(output)))
		_, _ = w.Write(output)
	}
}

func (s *Server) respondError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		apiErr = newAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
	}
	span := trace.SpanFromContext(r.Context())
	span.SetAttributes(attribute.String("resize.error", apiErr.code))
	if apiErr.status >= 500 {
		span.SetStatus(codes.Error, apiErr.code)
		s.logger.Error("resize failed", "error", err)
	} else {
		s.logger.Info("resize rejected", "code", apiErr.code, "message", apiErr.message)
	}
	writeError(w, apiErr)
}

func (s *Server) renderObject(_ http.ResponseWriter, r *http.Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	token, err := s.authenticate(ctx, r)
	if err != nil {
		return nil, err
	}
	var req RenderObjectRequest
	if err := decodeJSON(r, &req); err != nil {
		return nil, err
	}
	if err := validateObjectRef("source", req.Source); err != nil {
		return nil, err
	}
	if err := validateOptions(&req.Resize, &req.Output); err != nil {
		return nil, err
	}

	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("resize.source.bucket", req.Source.Bucket),
		attribute.String("resize.source.key", req.Source.Key),
	)

	_, source, err := s.openSource(ctx, token, req.Source)
	if err != nil {
		return nil, err
	}
	return s.convert(ctx, source, req.Resize, req.Output)
}

func (s *Server) renderBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	if _, err := s.authenticate(ctx, r); err != nil {
		return nil, err
	}
	resize, output, err := parseRenderQuery(r.URL.Query())
	if err != nil {
		return nil, err
	}
	if r.ContentLength > s.cfg.MaxSourceBytes {
		return nil, sourceTooLargeError()
	}

	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	// 空き待ちの間に http.Server の ReadTimeout が過ぎると、待った後に本文を読めない
	if deadline, ok := ctx.Deadline(); ok {
		if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil {
			return nil, fmt.Errorf("set read deadline: %w", err)
		}
	}
	source, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxSourceBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, sourceTooLargeError()
		}
		return nil, newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "failed to read body")
	}
	return s.convert(ctx, source, resize, output)
}

func parseRenderQuery(query url.Values) (ResizeOptions, OutputOptions, error) {
	resize := ResizeOptions{}
	output := OutputOptions{Format: "webp"}
	for name, target := range map[string]*int{
		"shortSide":   &resize.ShortSide,
		"maxLongSide": &resize.MaxLongSide,
		"quality":     &output.Quality,
	} {
		if !query.Has(name) {
			continue
		}
		value, err := strconv.Atoi(query.Get(name))
		if err != nil {
			return resize, output, newAPIError(http.StatusBadRequest, "INVALID_REQUEST", name+" must be an integer")
		}
		*target = value
	}
	if query.Has("onlyScaleDown") {
		value, err := strconv.ParseBool(query.Get("onlyScaleDown"))
		if err != nil {
			return resize, output, newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "onlyScaleDown must be a boolean")
		}
		resize.OnlyScaleDown = &value
	}
	err := validateOptions(&resize, &output)
	return resize, output, err
}

func (s *Server) authenticate(ctx context.Context, r *http.Request) (string, error) {
	token, err := bearerToken(r)
	if err != nil {
		return "", err
	}
	if err := s.verifier.Verify(ctx, token); err != nil {
		return "", newAPIError(http.StatusUnauthorized, "INVALID_TOKEN", "token verification failed")
	}
	return token, nil
}

func (s *Server) acquire(ctx context.Context) (release func(), err error) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, nil
	case <-ctx.Done():
		return nil, newAPIError(http.StatusServiceUnavailable, "BUSY", "too many concurrent requests")
	}
}

func sourceTooLargeError() *apiError {
	return newAPIError(http.StatusRequestEntityTooLarge, "TOO_LARGE", "source object exceeds size limit")
}

func (s *Server) resize(r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	token, err := s.authenticate(ctx, r)
	if err != nil {
		return err
	}

	var req ResizeRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if err := s.validate(&req); err != nil {
		return err
	}

	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("resize.source.bucket", req.Source.Bucket),
		attribute.String("resize.source.key", req.Source.Key),
		attribute.String("resize.destination.key", req.Destination.Key),
	)

	session, source, err := s.openSource(ctx, token, req.Source)
	if err != nil {
		return err
	}

	output, err := s.convert(ctx, source, req.Resize, req.Output)
	if err != nil {
		return err
	}

	if err := s.putDestination(ctx, session, req, output); err != nil {
		return newAPIError(http.StatusBadGateway, "STORAGE_ERROR", err.Error())
	}
	return nil
}

func (s *Server) openSource(ctx context.Context, token string, ref ObjectRef) (*storage.Session, []byte, error) {
	session, err := s.assumeRole(ctx, token)
	if err != nil {
		return nil, nil, newAPIError(http.StatusBadGateway, "STORAGE_ERROR", err.Error())
	}
	source, err := s.getSource(ctx, session, ref)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, nil, newAPIError(http.StatusNotFound, "SOURCE_NOT_FOUND", "source object not found")
	case errors.Is(err, storage.ErrTooLarge):
		return nil, nil, sourceTooLargeError()
	case err != nil:
		return nil, nil, newAPIError(http.StatusBadGateway, "STORAGE_ERROR", err.Error())
	}
	return session, source, nil
}

func (s *Server) assumeRole(ctx context.Context, token string) (*storage.Session, error) {
	ctx, span := tracer.Start(ctx, "sts.assume_role_with_web_identity")
	defer span.End()
	session, err := s.storage.AssumeWithWebIdentity(ctx, token)
	recordError(span, err)
	return session, err
}

func (s *Server) getSource(ctx context.Context, session *storage.Session, ref ObjectRef) ([]byte, error) {
	ctx, span := tracer.Start(ctx, "s3.get_object")
	defer span.End()
	source, err := session.Get(ctx, ref.Bucket, ref.Key, s.cfg.MaxSourceBytes)
	recordError(span, err)
	span.SetAttributes(attribute.Int("resize.source.bytes", len(source)))
	return source, err
}

func (s *Server) convert(ctx context.Context, source []byte, resize ResizeOptions, output OutputOptions) ([]byte, error) {
	_, span := tracer.Start(ctx, "image.resize")
	defer span.End()
	converted, err := image.Resize(
		source,
		s.cfg.MaxSourcePixels,
		image.ResizeSpec{
			ShortSide:     resize.ShortSide,
			MaxLongSide:   resize.MaxLongSide,
			OnlyScaleDown: *resize.OnlyScaleDown,
		},
		image.OutputSpec{Quality: output.Quality},
	)
	recordError(span, err)
	span.SetAttributes(attribute.Int("resize.output.bytes", len(converted)))
	switch {
	case errors.Is(err, image.ErrUnsupportedFormat):
		return nil, newAPIError(http.StatusUnsupportedMediaType, "UNSUPPORTED_FORMAT", "source format is not supported")
	case errors.Is(err, image.ErrTooManyPixels):
		return nil, newAPIError(http.StatusRequestEntityTooLarge, "TOO_LARGE", "source resolution exceeds limit")
	case errors.Is(err, image.ErrDecode):
		return nil, newAPIError(http.StatusUnprocessableEntity, "DECODE_FAILED", err.Error())
	case err != nil:
		return nil, err
	}
	return converted, nil
}

func (s *Server) putDestination(ctx context.Context, session *storage.Session, req ResizeRequest, output []byte) error {
	ctx, span := tracer.Start(ctx, "s3.put_object")
	defer span.End()
	err := session.Put(ctx, req.Destination.Bucket, req.Destination.Key, "image/webp", output)
	recordError(span, err)
	return err
}

func recordError(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func (s *Server) validate(req *ResizeRequest) error {
	for name, ref := range map[string]ObjectRef{"source": req.Source, "destination": req.Destination} {
		if err := validateObjectRef(name, ref); err != nil {
			return err
		}
	}
	if req.Source == req.Destination {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "source and destination must differ")
	}
	return validateOptions(&req.Resize, &req.Output)
}

func validateObjectRef(name string, ref ObjectRef) error {
	if ref.Bucket == "" {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", name+".bucket is required")
	}
	if err := validateKey(ref.Key); err != nil {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf("%s.key: %v", name, err))
	}
	return nil
}

func validateOptions(resize *ResizeOptions, output *OutputOptions) error {
	if resize.ShortSide < 1 {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "resize.shortSide must be >= 1")
	}
	if resize.MaxLongSide < resize.ShortSide {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "resize.maxLongSide must be >= resize.shortSide")
	}
	if resize.OnlyScaleDown == nil {
		onlyScaleDown := true
		resize.OnlyScaleDown = &onlyScaleDown
	}
	if output.Format != "webp" {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "output.format must be \"webp\"")
	}
	if output.Quality == 0 {
		output.Quality = defaultQuality
	}
	if output.Quality < 1 || output.Quality > 100 {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "output.quality must be 1..100")
	}
	return nil
}

func validateKey(key string) error {
	switch {
	case key == "":
		return errors.New("empty")
	case len(key) > maxKeyLength:
		return errors.New("too long")
	case strings.HasPrefix(key, "/"):
		return errors.New("must not start with /")
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return errors.New("contains empty, . or .. path segment")
		}
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return errors.New("contains control character")
		}
	}
	return nil
}

func decodeJSON(r *http.Request, target any) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxRequestBodyBytes)).Decode(target); err != nil {
		return newAPIError(http.StatusBadRequest, "INVALID_REQUEST", "malformed json: "+err.Error())
	}
	return nil
}

func bearerToken(r *http.Request) (string, error) {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) || len(header) == len(prefix) {
		return "", newAPIError(http.StatusUnauthorized, "INVALID_TOKEN", "missing bearer token")
	}
	return header[len(prefix):], nil
}

func writeError(w http.ResponseWriter, err *apiError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":   err.code,
		"message": err.message,
	})
}
