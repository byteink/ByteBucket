package handlers

import (
	"net/http"

	"ByteBucket/internal/storage"

	"github.com/gin-gonic/gin"
)

// syncWritesConfigKey is the Config-bucket key under which the runtime
// durability override is persisted ("true"/"false"). Absent means no override:
// the SYNC_WRITES environment baseline (default on) wins.
const syncWritesConfigKey = "syncwrites"

// SetSyncWrites seeds the startup default from the SYNC_WRITES env var.
func SetSyncWrites(on bool) { storage.SetSyncWrites(on) }

// syncWritesEnabled reports the live setting; read on every object write.
func syncWritesEnabled() bool { return storage.SyncWritesEnabled() }

// InitSyncWritesFromStore applies a persisted runtime override (if any) over
// the env default at startup so a UI toggle survives a restart. Returns the
// effective value for the caller to log.
func InitSyncWritesFromStore() (bool, error) {
	raw, err := storage.GetConfigValue(syncWritesConfigKey)
	if err != nil {
		return false, err
	}
	if raw != nil {
		storage.SetSyncWrites(string(raw) == "true")
	}
	return syncWritesEnabled(), nil
}

// syncWritesDTO is the admin API wire shape for the durability toggle.
type syncWritesDTO struct {
	Enabled bool `json:"enabled"`
}

// GetSyncWritesHandler returns the effective durability setting.
func GetSyncWritesHandler(c *gin.Context) {
	c.JSON(http.StatusOK, syncWritesDTO{Enabled: syncWritesEnabled()})
}

// PutSyncWritesHandler sets and persists the durability setting so it both
// applies live and survives a restart.
func PutSyncWritesHandler(c *gin.Context) {
	var d syncWritesDTO
	if err := c.ShouldBindJSON(&d); err != nil {
		respondError(c, http.StatusBadRequest, "InvalidArgument", "Invalid request body")
		return
	}
	val := "false"
	if d.Enabled {
		val = "true"
	}
	if err := storage.PutConfigValue(syncWritesConfigKey, []byte(val)); err != nil {
		respondError(c, http.StatusInternalServerError, "InternalError", "Failed to persist durability setting")
		return
	}
	storage.SetSyncWrites(d.Enabled)
	recordAudit(c, "config.sync", val, "")
	c.JSON(http.StatusOK, syncWritesDTO{Enabled: d.Enabled})
}
