package app

import (
	"context"
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) GetSetting(userID, key string) (string, error) {
	var row AppSetting
	err := s.DB.Where("user_id = ? AND key = ?", userID, key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if row.Value == nil {
		return "", nil
	}
	return *row.Value, nil
}
func (s *Server) SetSetting(userID, key, value string) error {
	return s.DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}, {Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"})}).Create(&AppSetting{ID: newID(), UserID: userID, Key: key, Value: &value, UpdatedAt: time.Now().UTC()}).Error
}
func (s *Server) ValidateServiceURL(raw string) error {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("URL must be an http(s) URL")
	}
	if u.User != nil {
		return errors.New("URL must not include credentials")
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return errors.New("invalid URL port")
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !s.Config.AllowPrivateServiceURLs && (host == "localhost" || host == "localhost.localdomain") {
		return errors.New("URL points to a local address; set ALLOW_PRIVATE_SERVICE_URLS=true to allow it")
	}
	if ip := net.ParseIP(host); ip != nil {
		if blockedIP(ip, s.Config.AllowPrivateServiceURLs) {
			return errors.New("URL points to a restricted network address")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil
	} // Python permits unresolved names; the request still fails at connection time.
	for _, ip := range ips {
		if blockedIP(ip, s.Config.AllowPrivateServiceURLs) {
			return errors.New("URL resolves to a restricted network address")
		}
	}
	return nil
}
func blockedIP(ip net.IP, allowPrivate bool) bool {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if allowPrivate {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || !ip.IsGlobalUnicast() {
		return true
	}
	for _, raw := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "2001::/32", "2002::/16"} {
		_, n, _ := net.ParseCIDR(raw)
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
