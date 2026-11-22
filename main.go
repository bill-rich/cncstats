package main

import (
	"archive/zip"
	"bytes"
	cgzip "compress/gzip"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/bill-rich/cncstats/docs"
	"github.com/bill-rich/cncstats/pkg/bitparse"
	"github.com/bill-rich/cncstats/pkg/coordinator"
	"github.com/bill-rich/cncstats/pkg/crashfile"
	"github.com/bill-rich/cncstats/pkg/feedback"
	"github.com/bill-rich/cncstats/pkg/iniparse"
	"github.com/bill-rich/cncstats/pkg/logfile"
	"github.com/bill-rich/cncstats/pkg/mapfile"
	"github.com/bill-rich/cncstats/pkg/serverlog"
	"github.com/bill-rich/cncstats/pkg/statsfile"
	"github.com/bill-rich/cncstats/pkg/zhreplay"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

// StatsUploadResponse represents the response for a successful stats upload.
type StatsUploadResponse struct {
	Message string `json:"message" example:"Stats stored successfully"`
	Seed    string `json:"seed" example:"12345"`
	Size    int    `json:"size" example:"8192"`
}

// ErrorResponse represents an error response.
type ErrorResponse struct {
	Error   string `json:"error" example:"Something went wrong"`
	Details string `json:"details,omitempty" example:"underlying error message"`
}

// @title CNC Stats API
// @version 2.0
// @description Replay parser and stats API for Command & Conquer Generals / Zero Hour
// @host localhost:8080
// @BasePath /
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description API key supplied as "Bearer <key>". Required on write endpoints when CNC_AUTH_REQUIRED is true.
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name X-API-Key
// @description API key supplied in the X-API-Key header. Alternative to the Authorization header.
func main() {
	// Parse command line arguments
	var (
		objData    = flag.String("objdata", "", "Path to CNC INI data directory")
		local      = flag.Bool("local", false, "Run in local mode (process single file)")
		trace      = flag.Bool("trace", false, "Enable trace logging")
		help       = flag.Bool("help", false, "Show help information")
		replayFile = flag.String("file", "", "Replay file to process (required in local mode)")
		noStores   = flag.Bool("no-stores", false, "Run without INI stores (fields will be blank)")
	)
	flag.Parse()

	// Show help if requested
	if *help {
		showHelp()
		return
	}

	// Determine objData path
	objDataPath := getObjDataPath(*objData)

	// Configure logrus for Heroku (output to stderr, JSON format in production)
	// Heroku captures stderr automatically
	log.SetOutput(os.Stderr)
	log.SetFormatter(&log.TextFormatter{
		FullTimestamp: true,
		DisableColors: os.Getenv("DYNO") != "", // Disable colors on Heroku
	})

	// Set log level
	if *trace || len(os.Getenv("TRACE")) > 0 {
		log.SetLevel(log.TraceLevel)
	} else {
		log.SetLevel(log.InfoLevel) // Ensure InfoLevel is set explicitly
	}

	// Tee the log stream to a file on the logs volume. Container stderr is
	// discarded when the container is recreated, which is exactly when we
	// lose the coordinator's record of a player's failed host/join attempt.
	// Best-effort: if the file can't be opened we keep running on stderr.
	if logSink := startFileLogging(); logSink != nil {
		defer logSink.Close()
	}

	log.Info("CNC Stats application starting...")

	// Handle local mode
	if *local || len(os.Getenv("LOCAL")) > 0 {
		var objectStore *iniparse.ObjectStore
		var powerStore *iniparse.PowerStore
		var upgradeStore *iniparse.UpgradeStore
		var err error

		// Initialize stores for local mode unless no-stores flag is set
		var colorStore *iniparse.ColorStore
		if !*noStores {
			objectStore, powerStore, upgradeStore, colorStore, err = initializeStores(objDataPath)
			if err != nil {
				log.WithError(err).Fatal("could not initialize stores")
			}
		}

		handleLocalMode(*replayFile, objectStore, powerStore, upgradeStore, colorStore)
		return
	}

	// Initialize stores for server mode unless no-stores flag is set
	var objectStore *iniparse.ObjectStore
	var powerStore *iniparse.PowerStore
	var upgradeStore *iniparse.UpgradeStore
	var colorStore *iniparse.ColorStore

	if !*noStores {
		log.Info("Initializing INI stores...")
		var err error
		objectStore, powerStore, upgradeStore, colorStore, err = initializeStores(objDataPath)
		if err != nil {
			log.WithError(err).Fatal("could not initialize stores")
		}
		log.Info("INI stores initialized successfully")
	} else {
		log.Info("Running without INI stores")
	}

	// Start the online coordinator (TCP signaling + UDP STUN/hole punch for
	// the game client's internet play). Runs alongside the web server on its
	// own ports; set COORD_DISABLED=1 to run stats-only.
	var coordSrv *coordinator.Server
	if os.Getenv("COORD_DISABLED") == "" {
		coordSrv = coordinator.NewServer()
		go func() {
			log.WithField("tcp", coordinator.TCPAddr).WithField("udp", coordinator.UDPAddr).Info("Starting online coordinator...")
			if err := coordSrv.Run(coordinator.TCPAddr, coordinator.UDPAddr); err != nil {
				log.WithError(err).Fatal("Failed to start coordinator")
			}
		}()
	} else {
		log.Info("Online coordinator disabled (COORD_DISABLED set)")
	}

	// Start web server
	log.Info("Starting web server...")
	startWebServer(objectStore, powerStore, upgradeStore, colorStore, coordSrv)
}

// Helper functions

// startFileLogging tees logrus onto a persistent per-day file in addition to
// stderr, so the log survives container recreation. The default location is
// a "server" subdirectory of the logs volume (LOGS_DIR), which is already
// mounted for client log uploads; SERVER_LOG_DIR overrides it and
// SERVER_LOG_RETAIN_DAYS (default 30) sets how long files are kept.
// Returns nil when file logging is disabled or unavailable - the caller
// keeps running on stderr either way.
func startFileLogging() *serverlog.Writer {
	dir := os.Getenv("SERVER_LOG_DIR")
	if dir == "" {
		dir = filepath.Join(logfile.LogsDir, "server")
	}
	if strings.EqualFold(dir, "off") || strings.EqualFold(dir, "none") {
		return nil
	}

	retain := 30
	if v := os.Getenv("SERVER_LOG_RETAIN_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			retain = n
		} else {
			log.WithField("value", v).Warn("could not parse SERVER_LOG_RETAIN_DAYS; using 30")
		}
	}

	w, err := serverlog.Open(dir, "cncstats", retain)
	if err != nil {
		log.WithError(err).WithField("dir", dir).
			Warn("could not open the persistent log file; logging to stderr only")
		return nil
	}
	log.SetOutput(io.MultiWriter(os.Stderr, w))
	log.WithField("file", w.Path()).WithField("retain_days", retain).
		Info("Persistent log file opened")
	return w
}

func showHelp() {
	fmt.Println("CNC Stats - Command and Conquer Replay Analyzer")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  cncstats [flags]")
	fmt.Println()
	fmt.Println("Flags:")
	fmt.Println("  -objdata string")
	fmt.Println("        Path to CNC INI data directory (default: /var/Data/INI or ./inizh/Data/INI in local mode)")
	fmt.Println("  -local")
	fmt.Println("        Run in local mode (process single file)")
	fmt.Println("  -file string")
	fmt.Println("        Replay file to process (required in local mode)")
	fmt.Println("  -trace")
	fmt.Println("        Enable trace logging")
	fmt.Println("  -no-stores")
	fmt.Println("        Run without INI stores (fields will be blank)")
	fmt.Println("  -help")
	fmt.Println("        Show this help information")
	fmt.Println()
	fmt.Println("Environment Variables:")
	fmt.Println("  CNC_INI    Path to CNC INI data directory")
	fmt.Println("  LOCAL      Set to any value to enable local mode")
	fmt.Println("  TRACE      Set to any value to enable trace logging")
}

func getObjDataPath(cliObjData string) string {
	// Command line argument takes precedence
	if cliObjData != "" {
		return cliObjData
	}

	// Check environment variable
	if envObjData := os.Getenv("CNC_INI"); envObjData != "" {
		return envObjData
	}

	// Default based on mode
	if len(os.Getenv("LOCAL")) > 0 {
		return "./inizh/Data/INI"
	}

	return "/var/Data/INI"
}

func initializeStores(objDataPath string) (*iniparse.ObjectStore, *iniparse.PowerStore, *iniparse.UpgradeStore, *iniparse.ColorStore, error) {
	objectStore, err := iniparse.NewObjectStore(objDataPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load object store: %w", err)
	}

	powerStore, err := iniparse.NewPowerStore(objDataPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load power store: %w", err)
	}

	upgradeStore, err := iniparse.NewUpgradeStore(objDataPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load upgrade store: %w", err)
	}

	colorStore, err := iniparse.NewColorStore(objDataPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("could not load color store: %w", err)
	}

	// The community balance patch (zulu 1.5.5+) reordered object and upgrade
	// IDs wholesale, so replays from those clients decode against a second
	// data tree. Missing tree is not fatal: 1.5.5+ replays then fall back to
	// the legacy stores, which is the old (wrong for them) behavior.
	communityPath := communityDataPath(objDataPath)
	if _, statErr := os.Stat(communityPath); statErr == nil {
		communityObjects, err := iniparse.NewObjectStore(communityPath)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not load community object store: %w", err)
		}
		communityUpgrades, err := iniparse.NewUpgradeStore(communityPath)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("could not load community upgrade store: %w", err)
		}
		iniparse.RegisterCommunityStores(communityObjects, communityUpgrades)
	} else {
		log.WithField("path", communityPath).Warn("community INI data (v1.5.5+) not found; 1.5.5+ replays will decode against legacy data")
	}

	return objectStore, powerStore, upgradeStore, colorStore, nil
}

// communityDataPath returns the INI tree for community-patch clients
// (zulu 1.5.5+). It defaults to the INI_v155 directory next to the legacy
// INI directory and can be overridden with CNC_INI_155.
func communityDataPath(objDataPath string) string {
	if env := os.Getenv("CNC_INI_155"); env != "" {
		return env
	}
	return filepath.Join(filepath.Dir(objDataPath), "INI_v155")
}

func handleLocalMode(replayFile string, objectStore *iniparse.ObjectStore, powerStore *iniparse.PowerStore, upgradeStore *iniparse.UpgradeStore, colorStore *iniparse.ColorStore) {
	// Use command line argument or fall back to first non-flag argument
	if replayFile == "" && flag.NArg() > 0 {
		replayFile = flag.Arg(0)
	}

	if replayFile == "" {
		log.Fatal("replay file is required in local mode. Use -file flag or provide as first argument")
	}

	file, err := os.Open(replayFile)
	if err != nil {
		log.WithError(err).Fatal("could not open file")
	}
	defer file.Close()

	bp := &bitparse.BitParser{
		Source:       file,
		ObjectStore:  objectStore,
		PowerStore:   powerStore,
		UpgradeStore: upgradeStore,
		ColorStore:   colorStore,
	}

	replay := zhreplay.NewReplay(bp)
	v2 := zhreplay.ConvertToBasicEnhancedReplayV2(replay)
	um, err := json.Marshal(v2)
	if err != nil {
		log.WithError(err).Fatal("could not marshal replay data")
	}

	fmt.Printf("%+v\n", string(um))
}

// apiKeyStore maps a valid API key to the name of the client it belongs to.
// Names are used for logging only; keys are the secret.
type apiKeyStore map[string]string

// loadAPIKeys parses CNC_API_KEYS, a comma-separated list of "name:key" pairs
// (e.g. "zulu:abc123,radarvan:def456,dev:ghi789"). Add, replace, or remove
// clients by editing the env var; no code change is needed. Malformed entries
// are logged and skipped.
func loadAPIKeys(raw string) apiKeyStore {
	store := apiKeyStore{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, key, ok := strings.Cut(pair, ":")
		name = strings.TrimSpace(name)
		key = strings.TrimSpace(key)
		if !ok || name == "" || key == "" {
			log.WithField("entry", pair).Warn("ignoring malformed CNC_API_KEYS entry; expected name:key")
			continue
		}
		store[key] = name
	}
	return store
}

// match returns the client name for a provided key, or "" if none match. All
// entries are checked with a constant-time compare and without an early exit
// so response timing doesn't reveal which (or whether a) key matched.
func (s apiKeyStore) match(provided string) string {
	got := []byte(provided)
	matched := ""
	for key, name := range s {
		if subtle.ConstantTimeCompare(got, []byte(key)) == 1 {
			matched = name
		}
	}
	return matched
}

// names returns the configured client names (no keys), for startup logging.
func (s apiKeyStore) names() []string {
	out := make([]string, 0, len(s))
	for _, name := range s {
		out = append(out, name)
	}
	return out
}

// authIsRequired reports whether write endpoints should enforce API keys. It
// reads CNC_AUTH_REQUIRED and defaults to true (secure by default) when unset
// or unparseable.
func authIsRequired() bool {
	v := os.Getenv("CNC_AUTH_REQUIRED")
	if v == "" {
		return true
	}
	required, err := strconv.ParseBool(v)
	if err != nil {
		log.WithField("value", v).Warn("could not parse CNC_AUTH_REQUIRED; defaulting to true")
		return true
	}
	return required
}

// apiKeyAuth returns Gin middleware that requires a valid API key on the
// request. The key may be supplied as "Authorization: Bearer <key>" or in the
// "X-API-Key" header. On success the matched client name is stored on the
// context under "client".
func apiKeyAuth(keys apiKeyStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		name := keys.match(extractAPIKey(c))
		if name == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, ErrorResponse{
				Error: "invalid or missing API key",
			})
			return
		}
		c.Set("client", name)
		c.Next()
	}
}

// apiKeyIdentify returns middleware that matches a provided API key and sets
// the client name on the context, but never aborts. Used in dry-run mode
// (CNC_AUTH_REQUIRED=false with CNC_API_KEYS set) to verify clients are
// sending keys correctly before enforcing auth.
func apiKeyIdentify(keys apiKeyStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		if name := keys.match(extractAPIKey(c)); name != "" {
			c.Set("client", name)
		}
		c.Next()
	}
}

// clientName returns the authenticated client name set by apiKeyAuth, or
// "anonymous" when auth is disabled and no client was matched.
func clientName(c *gin.Context) string {
	if name := c.GetString("client"); name != "" {
		return name
	}
	return "anonymous"
}

// isForced reports whether the caller requested a forced overwrite, via the
// force query parameter (?force=true) or the X-Force header.
func isForced(c *gin.Context) bool {
	if v, err := strconv.ParseBool(c.Query("force")); err == nil && v {
		return true
	}
	if v, err := strconv.ParseBool(c.GetHeader("X-Force")); err == nil && v {
		return true
	}
	return false
}

// extractAPIKey pulls the API key from the Authorization or X-API-Key header.
func extractAPIKey(c *gin.Context) string {
	if h := c.GetHeader("Authorization"); h != "" {
		if after, ok := strings.CutPrefix(h, "Bearer "); ok {
			return after
		}
		return h
	}
	return c.GetHeader("X-API-Key")
}

func startWebServer(objectStore *iniparse.ObjectStore, powerStore *iniparse.PowerStore, upgradeStore *iniparse.UpgradeStore, colorStore *iniparse.ColorStore, coordSrv *coordinator.Server) {
	router := gin.Default()

	// Transparently gzip JSON responses (notably the large /replay payload:
	// events + per-snapshot time series). Honors Accept-Encoding, so clients
	// that don't request gzip still get plain JSON. Already-compressed binary
	// endpoints (map files, zips) are excluded to avoid wasting CPU
	// recompressing them.
	router.Use(gzip.Gzip(gzip.DefaultCompression,
		gzip.WithExcludedPaths([]string{"/get_map_file", "/get_map", "/get_logs", "/zip"})))

	// Write endpoints are grouped behind a shared API key. Read endpoints
	// (map downloads, docs) stay open because game peers need them mid-lobby
	// and they're not destructive.
	writes := router.Group("/")
	if authIsRequired() {
		keys := loadAPIKeys(os.Getenv("CNC_API_KEYS"))
		if len(keys) == 0 {
			log.Fatal("CNC_AUTH_REQUIRED is true but no valid keys found in CNC_API_KEYS")
		}
		writes.Use(apiKeyAuth(keys))
		log.WithField("clients", keys.names()).Info("API key auth enabled for write endpoints")
	} else {
		keys := loadAPIKeys(os.Getenv("CNC_API_KEYS"))
		if len(keys) > 0 {
			writes.Use(apiKeyIdentify(keys))
			log.WithField("clients", keys.names()).Warn("authentication disabled (CNC_AUTH_REQUIRED=false); identifying clients for logging only. Write endpoints (/replay, /stats, /add_map) are UNAUTHENTICATED")
		} else {
			log.Warn("authentication disabled (CNC_AUTH_REQUIRED=false); write endpoints (/replay, /stats, /add_map) are UNAUTHENTICATED")
		}
	}

	// Replay endpoint
	writes.POST("/replay", func(c *gin.Context) {
		saveFileHandler(c, objectStore, powerStore, upgradeStore, colorStore)
	})

	// Stats upload endpoint - receives gzip-compressed JSON stats from Generals
	writes.POST("/stats", func(c *gin.Context) {
		uploadStatsHandler(c)
	})

	// Logs endpoints - clients post their per-match log files, retrieved as a zip by seed.
	// Both are authenticated: logs may contain sensitive client detail and aren't needed mid-lobby.
	writes.POST("/logs", uploadLogsHandler)
	writes.GET("/get_logs", getLogsHandler)

	// Crash reports from the Zulu GO client's sentry-native SDK. Not in the
	// writes group: the SDK cannot send our headers, so the shared key rides
	// in the DSN and arrives as sentry_key in X-Sentry-Auth, checked against
	// the same CNC_API_KEYS store. Stored under crash-YYYYMMDD so
	// /get_logs?seed=crash-YYYYMMDD returns a day's crashes as one zip.
	crashKeys := loadAPIKeys(os.Getenv("CNC_API_KEYS"))
	crashHandler := crashEnvelopeHandler(crashKeys, authIsRequired())
	router.POST("/crash/api/:project/envelope/", crashHandler)
	router.POST("/crash/api/:project/envelope", crashHandler)

	// Map endpoints
	router.GET("/map_exists", mapExistsHandler)
	writes.POST("/add_map", addMapHandler)
	router.GET("/get_map", getMapHandler)
	router.GET("/get_map_file", getMapFileHandler)
	router.GET("/list_map_assets", listMapAssetsHandler)

	// Coordinator status (read-only session/game counts; open like the other
	// read endpoints -- it exposes nothing beyond what the in-game browser
	// already shows any client).
	if coordSrv != nil {
		router.GET("/coordinator/status", func(c *gin.Context) {
			c.JSON(http.StatusOK, coordSrv.Status())
		})
	}

	// Player feedback (Discord sign-in, Linear intake). Off unless fully configured.
	if fbCfg, missing := feedback.LoadConfig(); len(missing) > 0 {
		log.Warnf("feedback disabled, missing or invalid environment variables: %s", strings.Join(missing, ", "))
		feedback.RegisterDisabled(router)
	} else {
		feedback.Register(router, fbCfg)
	}

	// Swagger UI (serves Swagger 2.0 interactive docs)
	router.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))

	// OpenAPI v3 spec (JSON and YAML)
	router.GET("/openapi3.json", func(c *gin.Context) {
		c.File("docs/openapi3.json")
	})
	router.GET("/openapi3.yaml", func(c *gin.Context) {
		c.File("docs/openapi3.yaml")
	})

	port := "8080"
	if len(os.Getenv("PORT")) > 0 {
		port = os.Getenv("PORT")
	}

	log.WithField("port", port).Info("Server starting")
	if err := router.Run(":" + port); err != nil {
		log.WithError(err).Fatal("Failed to start server")
	}
}

// saveFileHandler parses an uploaded replay file.
// @Summary Parse a replay file
// @Description Upload a .rep replay file and receive parsed replay data in v2 format. Stats fields are populated when a matching stats file exists.
// @Tags replay
// @Accept multipart/form-data
// @Produce json
// @Param file formData file true "Replay file to parse"
// @Success 200 {object} zhreplay.EnhancedReplayV2
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Security BearerAuth
// @Security ApiKeyAuth
// @Router /replay [post]
func saveFileHandler(c *gin.Context, objectStore *iniparse.ObjectStore, powerStore *iniparse.PowerStore, upgradeStore *iniparse.UpgradeStore, colorStore *iniparse.ColorStore) {
	file, err := c.FormFile("file")
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"message": "No file is received",
		})
		return
	}

	fileIn, err := file.Open()
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"message": "Could not open uploaded file",
		})
		return
	}
	defer fileIn.Close()

	bp := &bitparse.BitParser{
		Source:       fileIn,
		ObjectStore:  objectStore,
		PowerStore:   powerStore,
		UpgradeStore: upgradeStore,
		ColorStore:   colorStore,
	}

	replay := zhreplay.NewReplay(bp)

	// If a stats file exists for this seed, return enhanced v2 replay
	seed := replay.Header.Metadata.Seed

	log.WithFields(log.Fields{
		"seed":   seed,
		"map":    replay.Header.Metadata.MapPath,
		"client": clientName(c),
	}).Info("Replay parsed")
	if seed != "" && statsfile.Exists(seed) {
		stats, err := statsfile.Load(seed)
		if err != nil {
			log.WithError(err).Warn("Failed to load stats file, returning replay-only v2")
			c.JSON(http.StatusOK, zhreplay.ConvertToBasicEnhancedReplayV2(replay))
			return
		} else {
			v2Replay := zhreplay.ConvertToEnhancedReplayV2(replay, stats, objectStore)
			c.JSON(http.StatusOK, v2Replay)
			return
		}
	}

	// No stats file, return v2 with replay data only
	c.JSON(http.StatusOK, zhreplay.ConvertToBasicEnhancedReplayV2(replay))
}

// uploadStatsHandler stores a gzip-compressed stats payload.
// @Summary Upload game stats
// @Description Receive gzip-compressed JSON stats from a Generals game and store them keyed by seed. If a stats file already exists for the seed and the uploaded file is smaller, the upload is rejected with 409 unless force is set.
// @Tags stats
// @Accept octet-stream
// @Produce json
// @Param X-Game-Seed header string true "Game seed identifier"
// @Param force query bool false "Overwrite an existing stats file even if the upload is smaller (can also be set via the X-Force header)"
// @Success 200 {object} StatsUploadResponse
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 409 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Security BearerAuth
// @Security ApiKeyAuth
// @Router /stats [post]
func uploadStatsHandler(c *gin.Context) {
	seed := c.GetHeader("X-Game-Seed")
	if seed == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "X-Game-Seed header is required",
		})
		return
	}

	data, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to read request body",
			"details": err.Error(),
		})
		return
	}

	if len(data) == 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "Empty request body",
		})
		return
	}

	force := isForced(c)

	// Before the size comparison below, check that the upload is even the
	// same match as what is already stored. The key is the game seed, and on
	// a LAN that is GetTickCount() on the host, so two matches genuinely can
	// land on one key. Arbitrating those on file size means the bigger one
	// silently replaces a completely unrelated match, and nothing anywhere
	// records that it happened.
	//
	// Two players uploading the same match agree on map and roster, so this
	// costs the normal path nothing: it falls through to the size guard
	// exactly as before.
	if !force && statsfile.Exists(seed) {
		incoming, errIncoming := statsfile.ParseBytes(data)
		stored, errStored := statsfile.Load(seed)
		if errIncoming != nil {
			// Undecodable payload: leave it to the size guard rather than
			// invent an identity for it.
			log.WithError(errIncoming).WithField("seed", seed).
				Warn("Could not parse uploaded stats for identity check")
		} else if errStored != nil {
			log.WithError(errStored).WithField("seed", seed).
				Warn("Could not parse stored stats for identity check")
		} else {
			incomingID := statsfile.IdentityOf(incoming)
			storedID := statsfile.IdentityOf(stored)
			if !incomingID.SameMatch(storedID) {
				log.WithField("seed", seed).
					WithField("incoming", incomingID.String()).
					WithField("stored", storedID.String()).
					WithField("client", clientName(c)).
					Error("Seed collision: upload describes a different match than the stored one")
				c.AbortWithStatusJSON(http.StatusConflict, gin.H{
					"error":    "Stored stats for this seed describe a different match (seed collision); refusing to overwrite. Set force=true to override.",
					"seed":     seed,
					"incoming": incomingID.String(),
					"stored":   storedID.String(),
				})
				return
			}
		}
	}

	// Reject an upload that would replace an existing stats file with a
	// smaller one, unless the caller explicitly forces the overwrite. This
	// guards against a truncated or partial re-upload clobbering a more
	// complete stats file for the same match.
	if !force {
		if existing, err := statsfile.Size(seed); err == nil && int64(len(data)) < existing {
			log.WithField("seed", seed).
				WithField("size", len(data)).
				WithField("existing", existing).
				WithField("client", clientName(c)).
				Warn("Rejected smaller stats upload")
			c.AbortWithStatusJSON(http.StatusConflict, gin.H{
				"error":    "Stored stats file is larger than the uploaded file; refusing to overwrite. Set force=true to override.",
				"seed":     seed,
				"size":     len(data),
				"existing": existing,
			})
			return
		}
	}

	if err := statsfile.Store(seed, data); err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to store stats file",
			"details": err.Error(),
		})
		return
	}

	log.WithField("seed", seed).WithField("size", len(data)).WithField("client", clientName(c)).Info("Stats file stored")
	c.JSON(http.StatusOK, gin.H{
		"message": "Stats stored successfully",
		"seed":    seed,
		"size":    len(data),
	})
}

// uploadLogsHandler stores one or more log files for a match. The client
// sends a multipart form containing that player's log file(s); the match
// is identified by X-Game-Seed and the player by X-Player. Each form file
// is stored under <seed>/<player>/<original filename>. Call once per
// player (each call may carry multiple files).
//
// X-Game-Seed is an opaque storage key, not necessarily a game seed: the
// client also uploads here when an online host/join attempt fails before
// any match exists, using a per-day bucket ("connfail-YYYYMMDD") with the
// attempt timestamp in X-Player. pkg/logfile sanitizes both to a single
// path segment.
// @Summary Upload match log files for a player
// @Description Store one or more client log files for a match, keyed by game seed and grouped by player. Send a multipart/form-data body with one or more file parts (any field names); files are expected to be gzip-compressed by the client. Call once per player. The total request body is capped at 64 MiB.
// @Tags logs
// @Accept multipart/form-data
// @Produce json
// @Param X-Game-Seed header string true "Game seed identifying the match"
// @Param X-Player header string true "Player identifier the logs belong to"
// @Param files formData file true "One or more log files (gzip-compressed)"
// @Success 200 {object} map[string]any
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 413 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Security BearerAuth
// @Security ApiKeyAuth
// @Router /logs [post]
func uploadLogsHandler(c *gin.Context) {
	seed := c.GetHeader("X-Game-Seed")
	if seed == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "X-Game-Seed header is required",
		})
		return
	}
	player := c.GetHeader("X-Player")
	if player == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "X-Player header is required",
		})
		return
	}

	// Cap the total request body so a misbehaving (or malicious) client can't
	// exhaust server memory/disk. Logs are uploaded pre-gzipped by the client,
	// so a whole match's worth of one player's logs sits comfortably under
	// this ceiling; anything larger is rejected before it's read.
	const maxLogUploadBytes = 64 << 20 // 64 MiB per request, post-gzip
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxLogUploadBytes)

	form, err := c.MultipartForm()
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error":   "Log upload too large",
				"details": fmt.Sprintf("request body exceeds %d bytes", maxLogUploadBytes),
			})
			return
		}
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error":   "Could not parse multipart form",
			"details": err.Error(),
		})
		return
	}

	// Gather every file part regardless of field name so clients can use
	// whatever names are convenient.
	var files []*multipart.FileHeader
	for _, fhs := range form.File {
		files = append(files, fhs...)
	}
	if len(files) == 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "No log files received",
		})
		return
	}

	stored := make([]string, 0, len(files))
	var total int
	for _, fh := range files {
		fileIn, err := fh.Open()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"error":   "Could not open uploaded file",
				"details": err.Error(),
			})
			return
		}
		data, err := io.ReadAll(fileIn)
		fileIn.Close()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"error":   "Failed to read uploaded file",
				"details": err.Error(),
			})
			return
		}
		if err := logfile.Store(seed, player, fh.Filename, data); err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"error":   "Failed to store log file",
				"details": err.Error(),
			})
			return
		}
		stored = append(stored, fh.Filename)
		total += len(data)
	}

	log.WithFields(log.Fields{
		"seed":   seed,
		"player": player,
		"files":  len(stored),
		"size":   total,
		"client": clientName(c),
	}).Info("Log files stored")
	c.JSON(http.StatusOK, gin.H{
		"message": "Logs stored successfully",
		"seed":    seed,
		"player":  player,
		"files":   stored,
		"size":    total,
	})
}

// sentryAuthKey pulls the public key out of a Sentry request: the
// X-Sentry-Auth header ("Sentry sentry_version=7, sentry_key=<key>, ...") or,
// failing that, the sentry_key query parameter. "" when neither is present.
func sentryAuthKey(c *gin.Context) string {
	if h := c.GetHeader("X-Sentry-Auth"); h != "" {
		h = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(h), "Sentry"))
		for _, part := range strings.FieldsFunc(h, func(r rune) bool { return r == ',' || r == ' ' }) {
			if k, v, ok := strings.Cut(part, "="); ok && strings.TrimSpace(k) == "sentry_key" {
				return strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
	}
	return c.Query("sentry_key")
}

// crashEnvelopeHandler stores a Sentry envelope posted by the game client.
// @Summary Receive a crash report (Sentry envelope)
// @Description Endpoint for the Zulu GO client's sentry-native SDK, reached through a DSN of the form https://KEY@host/crash/PROJECT. Accepts a Sentry envelope (optionally gzip-encoded), authenticates sentry_key from X-Sentry-Auth against the configured API keys, and stores the envelope, event JSON, attachments (minidump) and a summary under crash-YYYYMMDD/<player>-HHMMSS-<event id>/. Retrieve with GET /get_logs?seed=crash-YYYYMMDD.
// @Tags logs
// @Accept octet-stream
// @Produce json
// @Param project path string true "Sentry project id from the DSN (any value)"
// @Param X-Sentry-Auth header string true "Sentry sentry_version=7, sentry_key=<api key>"
// @Success 200 {object} map[string]any
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 413 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /crash/api/{project}/envelope/ [post]
func crashEnvelopeHandler(keys apiKeyStore, authRequired bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		client := keys.match(sentryAuthKey(c))
		if client == "" && authRequired {
			c.AbortWithStatusJSON(http.StatusUnauthorized, ErrorResponse{
				Error: "invalid or missing sentry_key",
			})
			return
		}
		if client != "" {
			c.Set("client", client)
		}

		// A minidump of a 32-bit game plus the event fits in a few MB; the
		// cap keeps a runaway client from filling the volume in one POST.
		const maxCrashUploadBytes = 32 << 20
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxCrashUploadBytes)
		var reader io.Reader = c.Request.Body
		if strings.EqualFold(c.GetHeader("Content-Encoding"), "gzip") {
			gz, err := cgzip.NewReader(c.Request.Body)
			if err != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{
					Error: "body is not gzip", Details: err.Error(),
				})
				return
			}
			defer gz.Close()
			reader = io.LimitReader(gz, maxCrashUploadBytes+1)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, ErrorResponse{
					Error:   "Crash upload too large",
					Details: fmt.Sprintf("request body exceeds %d bytes", maxCrashUploadBytes),
				})
				return
			}
			c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{
				Error: "Failed to read request body", Details: err.Error(),
			})
			return
		}
		if len(body) > maxCrashUploadBytes {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, ErrorResponse{
				Error: "Crash upload too large (decompressed)",
			})
			return
		}

		env, err := crashfile.Parse(body)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{
				Error: "Not a Sentry envelope", Details: err.Error(),
			})
			return
		}
		// Session and other event-less envelopes carry nothing worth a
		// directory; acknowledge them so the SDK does not retry.
		if env.Event() == nil && !env.HasAttachment() {
			c.JSON(http.StatusOK, gin.H{"id": env.EventID()})
			return
		}
		stored, err := crashfile.Store(body, env, time.Now())
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, ErrorResponse{
				Error: "Failed to store crash report", Details: err.Error(),
			})
			return
		}

		log.WithFields(log.Fields{
			"seed":        stored.Seed,
			"player":      stored.Player,
			"event_id":    stored.EventID,
			"release":     stored.Release,
			"attachments": len(stored.Attachments),
			"size":        len(body),
			"client":      clientName(c),
		}).Info("Crash report stored")
		c.JSON(http.StatusOK, gin.H{"id": stored.EventID, "seed": stored.Seed, "player": stored.Player})
	}
}

// getLogsHandler returns a zip archive of every stored log file for a
// match. Entries inside the zip are named "<player>/<filename>" so the
// per-player grouping is preserved on extraction.
// @Summary Download all match logs as a zip
// @Description Returns a zip archive of every log file stored for the given match seed, with entries named "<player>/<filename>". 404 if no logs are stored for that seed.
// @Tags logs
// @Produce application/zip
// @Param seed query string true "Game seed identifying the match"
// @Success 200 {file} file "Zip archive (application/zip)"
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Security BearerAuth
// @Security ApiKeyAuth
// @Router /get_logs [get]
func getLogsHandler(c *gin.Context) {
	seed := c.Query("seed")
	if seed == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "seed query parameter is required",
		})
		return
	}

	files, err := logfile.List(seed)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to list logs",
			"details": err.Error(),
		})
		return
	}
	if len(files) == 0 {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
			"error": "no logs stored for that seed",
			"seed":  seed,
		})
		return
	}

	// Log files are text and modest in size; build the zip in memory.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var zipErr error
	for _, f := range files {
		data, err := logfile.Load(seed, f.Player, f.Name)
		if err != nil {
			// List said it's there; if Load disagrees, race with a
			// concurrent delete. Skip rather than abort.
			continue
		}
		entry, err := zw.Create(f.Player + "/" + f.Name)
		if err != nil {
			zipErr = err
			break
		}
		if _, err := entry.Write(data); err != nil {
			zipErr = err
			break
		}
	}
	if zipErr == nil {
		zipErr = zw.Close()
	}
	if zipErr != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to build zip archive",
			"details": zipErr.Error(),
		})
		return
	}

	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", seed+"-logs.zip"))
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// mapExistsHandler reports whether the server already has a map for the
// given CRC.
// @Summary Check whether a map exists on the server
// @Description Returns plain-text "true" if a .map file is already stored under MAPS_DIR for the given crc, "false" otherwise. Used by the Generals client right after a game ends to decide whether to upload its played map.
// @Tags maps
// @Produce plain
// @Param crc query string true "Map CRC (decimal, as emitted by MapMetaData::m_CRC)"
// @Success 200 {string} string "\"true\" or \"false\""
// @Failure 400 {object} ErrorResponse
// @Router /map_exists [get]
func mapExistsHandler(c *gin.Context) {
	crc := c.Query("crc")
	if crc == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "crc query parameter is required",
		})
		return
	}

	answer := "false"
	if mapfile.Exists(crc) {
		answer = "true"
	}
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.String(http.StatusOK, answer)
}

// addMapHandler ingests one map asset and writes it into MAPS_DIR/<crc>/.
// The Generals client makes one POST per asset (X-Map-File: map, preview,
// ini, str, solo, assets, readme), all sharing the same X-Map-CRC.
// @Summary Upload a map asset (.map / .tga / sidecar)
// @Description Stores one asset that makes up a map, keyed by X-Map-CRC. Supported X-Map-File values: "map", "preview", "ini", "str", "solo", "assets", "readme". Identical CRCs overwrite silently.
// @Tags maps
// @Accept octet-stream
// @Produce json
// @Param X-Map-CRC header string true "Map CRC (decimal); identifies the map"
// @Param X-Map-Name header string false "Original map path/name from the game (e.g. \"Maps\\Tournament Desert\\Tournament Desert.map\")"
// @Param X-Map-File header string true "Asset kind: \"map\", \"preview\", \"ini\", \"str\", \"solo\", \"assets\", \"readme\""
// @Param X-Game-Seed header string false "Game seed for telemetry correlation"
// @Success 200 {object} map[string]any
// @Failure 400 {object} ErrorResponse
// @Failure 401 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Security BearerAuth
// @Security ApiKeyAuth
// @Router /add_map [post]
func addMapHandler(c *gin.Context) {
	crc := c.GetHeader("X-Map-CRC")
	if crc == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "X-Map-CRC header is required",
		})
		return
	}
	kind := c.GetHeader("X-Map-File")
	if !mapfile.IsValidKind(kind) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error":   fmt.Sprintf("X-Map-File header must be one of %v", mapfile.AllKinds),
			"details": fmt.Sprintf("got %q", kind),
		})
		return
	}
	mapName := c.GetHeader("X-Map-Name")

	data, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to read request body",
			"details": err.Error(),
		})
		return
	}
	if len(data) == 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "Empty request body",
		})
		return
	}

	if err := mapfile.Store(crc, mapName, kind, data); err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to store map asset",
			"details": err.Error(),
		})
		return
	}

	log.WithFields(log.Fields{
		"crc":    crc,
		"kind":   kind,
		"size":   len(data),
		"name":   mapName,
		"client": clientName(c),
	}).Info("Map asset stored")
	c.JSON(http.StatusOK, gin.H{
		"message": "Map asset stored successfully",
		"crc":     crc,
		"kind":    kind,
		"size":    len(data),
	})
}

// getMapHandler returns a zip archive containing the .map file and (if
// stored) the .tga preview for the given CRC. Entries inside the zip are
// renamed to use the basename from the original X-Map-Name so the zip
// can be extracted directly into a Maps/<dir>/ folder.
// @Summary Download the map and preview as a zip
// @Description Returns a zip archive whose entries are the .map file and (if available) the .tga preview, named after the original map basename. Suitable for direct extraction into a Generals Maps/ subdirectory.
// @Tags maps
// @Produce application/zip
// @Param crc query string true "Map CRC (decimal)"
// @Success 200 {file} file "Zip archive (application/zip)"
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /get_map [get]
func getMapHandler(c *gin.Context) {
	crc := c.Query("crc")
	if crc == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "crc query parameter is required",
		})
		return
	}

	if !mapfile.Exists(crc) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
			"error": "no map stored for that crc",
			"crc":   crc,
		})
		return
	}

	mapName := mapfile.LoadName(crc)
	base := mapfile.BaseName(mapName)

	// Build the zip in memory; map plus sidecars top out around a MB.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	var zipErr error
	for _, kind := range mapfile.AvailableKinds(crc) {
		data, err := mapfile.LoadAsset(crc, kind)
		if err != nil {
			// AvailableKinds said it's there; if LoadAsset disagrees,
			// race with concurrent deletion. Skip rather than abort.
			continue
		}
		entry, err := zw.Create(mapfile.ZipEntryName(base, kind))
		if err != nil {
			zipErr = err
			break
		}
		if _, err := entry.Write(data); err != nil {
			zipErr = err
			break
		}
	}
	if zipErr == nil {
		zipErr = zw.Close()
	}
	if zipErr != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to build zip archive",
			"details": zipErr.Error(),
		})
		return
	}

	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base+".zip"))
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// getMapFileHandler returns the raw bytes of one stored asset. Used by
// game peers who download maps mid-lobby and don't want to ship a zip
// parser in the client.
// @Summary Download a single map asset
// @Description Returns raw bytes for one stored asset kind. 404 if either the CRC isn't known or that kind wasn't uploaded.
// @Tags maps
// @Produce octet-stream
// @Param crc query string true "Map CRC (decimal)"
// @Param kind query string true "Asset kind: \"map\", \"preview\", \"ini\", \"str\", \"solo\", \"assets\", \"readme\""
// @Success 200 {file} file "Raw asset bytes (application/octet-stream)"
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /get_map_file [get]
func getMapFileHandler(c *gin.Context) {
	crc := c.Query("crc")
	if crc == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "crc query parameter is required",
		})
		return
	}
	kind := c.Query("kind")
	if !mapfile.IsValidKind(kind) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error":   fmt.Sprintf("kind query parameter must be one of %v", mapfile.AllKinds),
			"details": fmt.Sprintf("got %q", kind),
		})
		return
	}

	data, err := mapfile.LoadAsset(crc, kind)
	if err != nil {
		if os.IsNotExist(err) {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
				"error": "asset not stored",
				"crc":   crc,
				"kind":  kind,
			})
			return
		}
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to load asset",
			"details": err.Error(),
		})
		return
	}

	c.Data(http.StatusOK, "application/octet-stream", data)
}

// listMapAssetsHandler returns the set of asset kinds present on disk
// for a given CRC, plus the stored map name. Lets a peer fetch only
// what's actually available without probing every kind with a HEAD/GET.
// @Summary List stored asset kinds for a CRC
// @Description Returns JSON: {"crc": "...", "name": "...", "kinds": ["map","preview","ini",...]}. Empty kinds array if the CRC is unknown.
// @Tags maps
// @Produce json
// @Param crc query string true "Map CRC (decimal)"
// @Success 200 {object} map[string]any
// @Failure 400 {object} ErrorResponse
// @Router /list_map_assets [get]
func listMapAssetsHandler(c *gin.Context) {
	crc := c.Query("crc")
	if crc == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "crc query parameter is required",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"crc":   crc,
		"name":  mapfile.LoadName(crc),
		"kinds": mapfile.AvailableKinds(crc),
	})
}
