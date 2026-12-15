package middleware

import (
	"fmt"
	"net/http"
	"strings"

	"ByteBucket/internal/storage"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

var uploadSlots = make(chan struct{}, 32)
var rejectedUploads = prometheus.NewCounter(prometheus.CounterOpts{Name: "bytebucket_uploads_rejected_total", Help: "Writes refused by admission control."})

// ConfigureCapacity sets the shared limits before creating either router.
func ConfigureCapacity() error {
	slots, err := storage.PositiveLimit("MAX_CONCURRENT_UPLOADS", 32)
	if err != nil {
		return err
	}
	if slots > 4096 {
		return fmt.Errorf("MAX_CONCURRENT_UPLOADS exceeds 4096")
	}
	if err := storage.ConfigureDiskReserve(); err != nil {
		return err
	}
	uploadSlots = make(chan struct{}, slots)
	return nil
}

func UploadAdmission(admin bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		req := c.Request
		if admin && !strings.HasPrefix(req.URL.Path, "/api/s3/") {
			c.Next()
			return
		}
		write := req.Method == http.MethodPut || req.Method == http.MethodPost
		if !write && req.ContentLength == 0 {
			c.Next()
			return
		}
		select {
		case uploadSlots <- struct{}{}:
			defer func() { <-uploadSlots }()
		default:
			rejectUpload(c)
			return
		}
		if _, err := storage.CheckDiskCapacity(uint64(max(1, req.ContentLength))); err != nil {
			rejectUpload(c)
			return
		}
		c.Next()
	}
}

func rejectUpload(c *gin.Context) {
	rejectedUploads.Inc()
	c.Header("Retry-After", "1")
	writeSlowDown(c)
}

func StorageReady() bool {
	_, err := storage.CheckDiskCapacity(1)
	return !storage.RecoveryRequired() && err == nil && storage.ProbeVolume(storage.ObjectsRoot) == nil && storage.ProbeVolume(storage.UploadsRoot) == nil
}

func init() {
	prometheus.MustRegister(rejectedUploads,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "bytebucket_storage_ready", Help: "Whether the upload and object volumes accept writes."}, func() float64 {
			if StorageReady() {
				return 1
			}
			return 0
		}),
		diskGauge("available_bytes", "Bytes available on the data volume.", func(s storage.DiskCapacity) float64 { return float64(s.AvailableBytes) }),
		diskGauge("available_inodes", "Available inodes, or -1 if unsupported.", func(s storage.DiskCapacity) float64 { return float64(s.AvailableInodes) }),
		diskGauge("min_free_bytes", "Configured byte reserve.", func(s storage.DiskCapacity) float64 { return float64(s.MinBytes) }),
		diskGauge("min_free_inodes", "Configured inode reserve.", func(s storage.DiskCapacity) float64 { return float64(s.MinInodes) }),
	)
}

func diskGauge(name, help string, value func(storage.DiskCapacity) float64) prometheus.GaugeFunc {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "bytebucket_storage_" + name, Help: help}, func() float64 {
		stats, err := storage.CheckDiskCapacity(0)
		if err != nil && !storage.IsCapacityError(err) {
			return 0
		}
		return value(stats)
	})
}
