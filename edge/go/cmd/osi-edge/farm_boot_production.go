package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"osi-edge/internal/farmboot"
)

// The production farm-boot provider. It admits exactly one schema: the 0.9
// release named by edge/reference.pin. On every start it either
//
//   - creates the database from the 0.9 seed, when neither the database, any
//     of its sidecars nor any hold exists (a fresh card);
//   - hands an existing database to the ownership check, which opens it only
//     when its ledger, catalog and stored fingerprints equal the 0.9 reference
//     (a 0.9 card copy on first start, the same database on every later
//     start); or
//   - refuses with a fixed reason.
//
// The start does not run PRAGMA integrity_check. Page damage the identity
// reads do not see is reported after the start by the asynchronous
// quick_check (database_damaged in the stats answer), as on 0.9; it does not
// stop the runtime. The full integrity_check gates an imported copy before it
// is published (farmboot.PreflightImportedCopy).
//
// The source card is never opened: the copy at the database path is the
// stage, and the retained 0.9 card is the rollback.

// The 0.9 release inputs on the image. The seed is the one every image already
// ships (conf/<profile>/files/usr/share/db/farming.db); the osi-edge package
// stages the manifest it is stamped from (database/migrations/ordered/
// CHECKSUMS.json). Neither is trusted for its location: both must match the
// digests below, or the provider refuses before it touches the farm.
const (
	farmReleaseSeedPath     = "/usr/share/db/farming.db"
	farmReleaseManifestPath = "/usr/share/osi-edge/CHECKSUMS.json"
)

// The pinned 0.9 release: the commit in edge/reference.pin and the SHA-256 of
// both files at that commit. TestFarmReleasePin ties the three to the
// repository, so a repin changes edge/reference.pin and these values together.
const (
	farmReleaseCommit      = "de8abaa01c6bae12f8f4c4ce1e9cb9fcb5ba0daf"
	farmReleaseSeedSHA     = "f39018a1cc57b6b63ef59c49c8cf9da2014a6dadadbc2249272784a5b57d1cc0"
	farmReleaseManifestSHA = "5c06e6fa111f9aa6c245a588440e3e439bed1af51edf42632b05df78c8d13c6c"
)

// Ownership paths. OpenWrt links /var to /tmp, and the ownership walk refuses
// any symlink, so the lock and the identity restart sentinel (which
// osi-identityd writes as /var/run/osi-identity-restart.json) are named by
// their real directories.
const (
	farmBootLockPath     = "/tmp/lock/osi-edge-boot.lock"
	farmBootSentinelPath = "/tmp/run/osi-identity-restart.json"
	// The service runs one instance under procd; the flock on the lock path
	// is what keeps a second start out. The generation is a fixed name.
	farmBootGeneration = "runtime"
)

// farmBootHoldSuffixes are the three database recovery holds beside the
// database, the same the init script and the ownership check refuse.
var farmBootHoldSuffixes = []string{".osi-recovery", ".legacy-device-fk-repair.lock", ".legacy-device-fk-writer-hold"}

// farmBootPolicy is the ownership policy of the production provider: the zero
// value, root:root. Only tests replace it, in process.
var farmBootPolicy farmboot.FSPolicy

var errFarmBootRefused = errors.New("farm boot: refused")

// farmBootRefuse logs one fixed reason word and returns the provider error.
// openOwnedFarmDB turns it into its own fixed error.
func farmBootRefuse(reason string) (farmBootInput, error) {
	log.Printf("farm boot refused: %s", reason)
	return farmBootInput{}, errFarmBootRefused
}

func productionFarmBootInput(ctx context.Context, path string) (farmBootInput, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return farmBootRefuse("path")
	}
	seed, ref, err := farmReleaseReference(ctx)
	if err != nil {
		return farmBootRefuse("release_reference")
	}
	journal := filepath.Join(filepath.Dir(absolute), "osi-account-link-config.json")
	sentinel := imagePath(farmBootSentinelPath)
	lock := imagePath(farmBootLockPath)
	created, reason := createFarmDBIfFresh(absolute, seed, []string{journal, sentinel}, lock)
	if reason != "" {
		return farmBootRefuse(reason)
	}
	stage, reason := farmStageEvidence(absolute)
	if reason != "" {
		return farmBootRefuse(reason)
	}
	if created {
		log.Printf("farm boot: created the database from the 0.9 seed")
	}
	return farmBootInput{
		OwnershipRequest: farmboot.OwnershipRequest{
			Reference:              ref,
			Stage:                  stage,
			DBPath:                 absolute,
			LockPath:               lock,
			AccountLinkJournalPath: journal,
			IdentitySentinelPath:   sentinel,
			// The ownership check repeats its own identity, digest and hold
			// checks around the handoff; there is nothing else to recheck.
			Recheck: func(context.Context) error { return nil },
			Policy:  farmBootPolicy,
		},
		// The value the init resolved through the identity helper, as it
		// gave the former boot runner.
		GatewayEUI: os.Getenv("DEVICE_EUI"),
	}, nil
}

// farmReleaseReference reads the image's 0.9 seed and manifest and builds the
// reference from them; ReferenceFromSeed checks both pinned digests. It returns
// the seed bytes it checked, so a fresh card gets exactly those.
func farmReleaseReference(ctx context.Context) ([]byte, *farmboot.Reference, error) {
	seedPath := imagePath(farmReleaseSeedPath)
	seed, err := os.ReadFile(seedPath)
	if err != nil || sha256Hex(seed) != farmReleaseSeedSHA {
		return nil, nil, errFarmBootRefused
	}
	manifest, err := os.ReadFile(imagePath(farmReleaseManifestPath))
	if err != nil {
		return nil, nil, errFarmBootRefused
	}
	ref, err := farmboot.ReferenceFromSeed(ctx, seedPath, farmReleaseSeedSHA, manifest, farmReleaseManifestSHA)
	if err != nil {
		return nil, nil, err
	}
	return seed, ref, nil
}

// farmBootAbsent reports whether nothing, not even a dangling link, is at path.
// Any other answer, an unreadable parent included, counts as present.
func farmBootAbsent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// farmBootFresh reports fresh when neither path, any sidecar nor any hold
// exists. An existing database is neither fresh nor refused; anything else is
// a refusal with a fixed reason word.
func farmBootFresh(path string, holds []string) (fresh bool, reason string) {
	if _, err := os.Lstat(path); err == nil {
		return false, ""
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, "database_unreadable"
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if !farmBootAbsent(path + suffix) {
			return false, "orphan_sidecar"
		}
	}
	for _, hold := range holds {
		if !farmBootAbsent(hold) {
			return false, "hold"
		}
	}
	return true, ""
}

// createFarmDBIfFresh writes seed to path when neither path, any sidecar nor
// any hold exists; holds names the two holds outside the three database
// suffixes. farmboot.CreateFresh does the write under the boot lock with the
// ownership check's directory walk and rules, checks the fresh state again
// under the lock, and keeps a database that appears meanwhile for inspection.
// It returns a fixed reason word on refusal.
func createFarmDBIfFresh(path string, seed []byte, holds []string, lockPath string) (created bool, reason string) {
	for _, suffix := range farmBootHoldSuffixes {
		holds = append(holds, path+suffix)
	}
	if fresh, reason := farmBootFresh(path, holds); !fresh {
		return false, reason
	}
	if sha256Hex(seed) != farmReleaseSeedSHA {
		return false, "release_seed"
	}
	created, err := farmboot.CreateFresh(path, lockPath, farmBootPolicy, seed, func() (bool, string) {
		return farmBootFresh(path, holds)
	})
	if err != nil {
		var oe *farmboot.OwnershipError
		if errors.As(err, &oe) {
			return created, oe.Phase + "_" + oe.Detail
		}
		return created, "create"
	}
	return created, ""
}

// farmStageEvidence digests the main file and the -wal as they stand now. The
// ownership check digests them again through pinned descriptors after taking
// the lock and refuses any difference. DisposableStage lets the ownership
// check read a WAL-mode database: a database with a -wal is read through it,
// and SQLite then creates or updates the derived -shm.
func farmStageEvidence(path string) (farmboot.StageEvidence, string) {
	main, err := fileSHA256(path)
	if err != nil {
		return farmboot.StageEvidence{}, "database_unreadable"
	}
	stage := farmboot.StageEvidence{
		SelectedGeneration: farmBootGeneration, HeldGeneration: farmBootGeneration, HoldActive: true,
		DisposableStage: true, MainSHA256: main,
	}
	switch _, err := os.Lstat(path + "-wal"); {
	case err == nil:
		wal, err := fileSHA256(path + "-wal")
		if err != nil {
			return farmboot.StageEvidence{}, "wal_unreadable"
		}
		stage.WALPresent, stage.WALSHA256 = true, wal
	case !errors.Is(err, fs.ErrNotExist):
		return farmboot.StageEvidence{}, "wal_unreadable"
	}
	return stage, ""
}

// fileSHA256 digests a regular file. The open neither follows a symlink nor
// waits on a FIFO, and anything but a regular file (a FIFO, a device such as
// /dev/zero, a directory) is refused before the first read, so a digest cannot
// stall the start.
func fileSHA256(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", errFarmBootRefused
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
