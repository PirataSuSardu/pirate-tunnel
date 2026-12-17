package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// Backup file: the whole configuration (listeners, users with limits, alerts,
// Telegram, maintenance, Frida, automation, admin login). Optionally encrypted
// with a password (PBKDF2-SHA256 + AES-256-GCM).

const backupApp = "PirateTunnel"

type BackupFile struct {
	App       string          `json:"app"`
	Version   string          `json:"version"`
	Created   int64           `json:"created"`
	Encrypted bool            `json:"encrypted"`
	Config    json.RawMessage `json:"config,omitempty"`
	Salt      string          `json:"salt,omitempty"`
	Nonce     string          `json:"nonce,omitempty"`
	Data      string          `json:"data,omitempty"`
}

const backupIter = 300000

func backupKey(pw string, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, pw, salt, backupIter, 32)
}

func MakeBackup(c Config, password string) (BackupFile, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return BackupFile{}, err
	}
	f := BackupFile{App: backupApp, Version: version, Created: time.Now().Unix()}
	if password == "" {
		f.Config = raw
		return f, nil
	}
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	rand.Read(salt)
	rand.Read(nonce)
	key, err := backupKey(password, salt)
	if err != nil {
		return BackupFile{}, err
	}
	blk, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(blk)
	f.Encrypted = true
	f.Salt = base64.StdEncoding.EncodeToString(salt)
	f.Nonce = base64.StdEncoding.EncodeToString(nonce)
	f.Data = base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, raw, []byte(backupApp)))
	return f, nil
}

func ReadBackup(f BackupFile, password string) (Config, error) {
	var c Config
	if f.App != backupApp {
		return c, errors.New("this is not a PirateTunnel backup file")
	}
	raw := []byte(f.Config)
	if f.Encrypted {
		if password == "" {
			return c, errors.New("this backup is encrypted: enter its password")
		}
		salt, e1 := base64.StdEncoding.DecodeString(f.Salt)
		nonce, e2 := base64.StdEncoding.DecodeString(f.Nonce)
		data, e3 := base64.StdEncoding.DecodeString(f.Data)
		if e1 != nil || e2 != nil || e3 != nil || len(nonce) != 12 {
			return c, errors.New("backup file is damaged")
		}
		key, err := backupKey(password, salt)
		if err != nil {
			return c, err
		}
		blk, _ := aes.NewCipher(key)
		gcm, _ := cipher.NewGCM(blk)
		if raw, err = gcm.Open(nil, nonce, data, []byte(backupApp)); err != nil {
			return c, errors.New("wrong password, or the file is damaged")
		}
	}
	if len(raw) == 0 {
		return c, errors.New("backup file has no configuration")
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, errors.New("backup file is damaged: " + err.Error())
	}
	// fill sections older backups do not have
	if !jsonHas(raw, "automation") {
		c.Automation = defaultAutomation()
	}
	if !jsonHas(raw, "maintenance") {
		c.Maintenance = defaultMaintenance()
	}
	if !jsonHas(raw, "frida") {
		c.Frida = defaultFrida()
	}
	if c.Admin.Hash == "" || c.Admin.Salt == "" || c.Admin.Username == "" {
		return c, errors.New("backup file has no admin login")
	}
	normalize(&c)
	return c, validate(&c)
}

func jsonHas(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
