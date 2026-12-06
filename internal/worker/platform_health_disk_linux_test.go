//go:build linux

package worker

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The alert threshold is the deploy admission bar, which compares df -Pk's
// Available column. The sample must report the same quantity.
func TestStatfsDiskSampleMatchesDF(t *testing.T) {
	t.Parallel()
	df, err := exec.LookPath("df")
	if err != nil {
		t.Skip("df is unavailable on this host")
	}
	dir := t.TempDir()
	sample, err := statfsDiskSample(dir)
	require.NoError(t, err, "statfs should read a mounted directory")
	out, err := exec.Command(df, "-Pk", dir).Output() // #nosec G204 -- fixed binary and test-owned path
	require.NoError(t, err, "df should describe the same directory")
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.Len(t, lines, 2, "df -P should print a header and one filesystem row")
	fields := strings.Fields(lines[1])
	require.GreaterOrEqual(t, len(fields), 6, "df -P rows should have six columns")
	totalKiB, err := strconv.ParseUint(fields[1], 10, 64)
	require.NoError(t, err, "df size should be numeric")
	availableKiB, err := strconv.ParseUint(fields[3], 10, 64)
	require.NoError(t, err, "df Available should be numeric")

	// Other writers can change free space between the two reads.
	const tolerance = 256 << 20
	require.InDelta(t, float64(availableKiB*1024), float64(sample.availableBytes), tolerance, "available bytes should match df's Available column, which excludes root-reserved blocks")
	require.InDelta(t, float64(totalKiB*1024), float64(sample.totalBytes), 1<<20, "total bytes should match df's filesystem size")
}

func TestStatfsDiskSampleReportsMissingPath(t *testing.T) {
	t.Parallel()
	_, err := statfsDiskSample("/nonexistent/143-disk-probe")
	require.ErrorContains(t, err, "statfs /nonexistent/143-disk-probe", "a missing probe path should fail with the path in the error")
}
