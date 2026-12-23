package devlease

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"golang.org/x/sys/unix"
)

func normalized(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r == '_' || r == '-' || unicode.IsSpace(r) }), " ")
}

// DeviceRequest contains the immutable input shared by automatic approval
// and a later manual decision. Only the SDK may assign a native identifier.
type DeviceRequest struct {
	Kind, Name, Profile, OS, Image, Reason string
}

type storedRequest struct {
	DeviceRequest
	status, result  string
	createdNativeID *string
}

func getRequest(db *DB, id int) (storedRequest, error) {
	var r storedRequest
	err := db.QueryRow(`SELECT kind,name,profile,os,image,reason,status,result,created_native_id
		FROM requests WHERE id=?`, id).Scan(&r.Kind, &r.Name, &r.Profile, &r.OS, &r.Image,
		&r.Reason, &r.status, &r.result, &r.createdNativeID)
	if errors.Is(err, sql.ErrNoRows) {
		return r, bad("no request %d", id)
	}
	return r, err
}

func requestDevice(db *DB, req DeviceRequest) (Row, error) {
	kind, name := req.Kind, req.Name
	if err := pruneIfDue(db); err != nil {
		return nil, err
	}
	if err := syncDevices(context.Background(), db, kind, false); err != nil {
		return nil, err
	}
	rows, err := db.All("SELECT * FROM devices WHERE kind=? AND present=1", kind)
	if err != nil {
		return nil, err
	}
	target := normalized(req.Profile)
	for _, r := range rows {
		d := deviceFromRow(r)
		model := normalized(d.Name)
		same := model == target || kind == "android" && strings.Contains(model, target)
		if d.Name == name || same && osMatches(d.OS, req.OS) {
			return Row{"status": "exists", "device": d.Name, "id": d.NativeID}, nil
		}
	}
	var disk unix.Statfs_t
	if err := unix.Statfs(homeDir(), &disk); err != nil {
		return nil, err
	}
	var auto bool
	var id int
	out := Row{"status": "pending"}
	err = db.Tx(func() error {
		r, err := db.One(`SELECT id FROM requests WHERE kind=? AND name=? AND status IN ('pending','approved')`, kind, name)
		if err != nil {
			return err
		}
		if r != nil {
			out["request"] = r["id"]
			return nil
		}
		var count int
		if err = db.QueryRow("SELECT COUNT(*) FROM devices WHERE kind=? AND present=1", kind).Scan(&count); err != nil {
			return err
		}
		limit, err := db.Cfg("max_devices_" + kind)
		if err != nil {
			return err
		}
		freeGB, err := db.Cfg("min_free_gb")
		if err != nil {
			return err
		}
		auto = count < limit && float64(disk.Bavail)*float64(disk.Bsize)/1e9 >= float64(freeGB)
		result, err := db.Exec(`INSERT INTO requests(kind,name,profile,os,image,holder,reason,status,created_at)
			VALUES(?,?,?,?,?,?,?,'pending',?)`, kind, name, req.Profile, req.OS, req.Image, holder(), req.Reason, now())
		if err != nil {
			return err
		}
		n, err := result.LastInsertId()
		id = int(n)
		out["request"] = id
		out["note"] = "the pool is at its size limit or the disk is nearly full: a human must approve it"
		return err
	})
	if err != nil {
		return nil, err
	}
	if auto {
		return decide(db, id, true)
	}
	return out, nil
}

// decide claims a pending request before invoking the SDK. Once creation has
// succeeded, retries only register the existing native ID, never create again.
func decide(db *DB, id int, approve bool) (Row, error) {
	var r storedRequest
	var out Row
	var registering bool
	err := db.Tx(func() error {
		var err error
		r, err = getRequest(db, id)
		if err != nil {
			return err
		}
		registering = approve && r.status == "approved" && r.createdNativeID != nil
		if registering {
			return nil
		}
		if r.status != "pending" {
			out = Row{"request": id, "status": r.status, "result": r.result}
			return nil
		}
		status := "approved"
		if !approve {
			status = "rejected"
			out = Row{"status": status, "request": id}
		}
		_, err = db.Exec("UPDATE requests SET status=?, decided_at=? WHERE id=?", status, now(), id)
		return err
	})
	if out != nil || err != nil {
		return out, err
	}
	if !registering {
		native, createErr := createDevice(r.DeviceRequest)
		err = db.Tx(func() error {
			if createErr != nil {
				out = Row{"status": "failed", "request": id, "error": createErr.Error()}
				_, err := db.Exec("UPDATE requests SET status='failed',result=?,decided_at=? WHERE id=?", createErr.Error(), now(), id)
				return err
			}
			_, err := db.Exec("UPDATE requests SET created_native_id=?,result='registration pending' WHERE id=?", native, id)
			return err
		})
		if err != nil || out != nil {
			return out, err
		}
	}
	return registerRequest(db, r.Kind, id)
}

func registerRequest(db *DB, kind string, id int) (Row, error) {
	if scanErr := syncDevices(context.Background(), db, kind, true); scanErr != nil {
		err := db.Tx(func() error {
			_, err := db.Exec("UPDATE requests SET result=? WHERE id=? AND status='approved'", "registration pending: "+scanErr.Error(), id)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	current, err := getRequest(db, id)
	if err != nil {
		return nil, err
	}
	if current.status != "created" {
		return Row{"status": current.status, "request": id, "result": current.result}, nil
	}
	return Row{"status": "created", "request": id, "device": current.Name, "id": current.createdNativeID}, nil
}
