package model

import (
	"crypto/subtle"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const RoleServerAdmin = "_admin"

type AdminUser struct {
	Username string
	Password string
}

func (u AdminUser) String() string {
	return "<AdminUser Username=" + u.Username + ">"
}

func (u AdminUser) Session() *Session {
	return &Session{
		Name:  u.Username,
		Roles: []string{RoleServerAdmin},
	}
}

type AdminUsers []AdminUser

func (a AdminUsers) Authenticate(username, password string) *AdminUser {
	for _, user := range a {
		if user.Username == username && subtle.ConstantTimeCompare([]byte(user.Password), []byte(password)) == 1 {
			return &user
		}
	}
	return nil
}

// Has reports whether there is an admin with the username.
func (a AdminUsers) Has(username string) bool {
	return slices.ContainsFunc(a, func(u AdminUser) bool { return u.Username == username })
}

const adminHashPrefix = "-pbkdf2-"

// IsHashedAdminPassword reports whether the value of the admins config section
// is hashed already.
func IsHashedAdminPassword(value string) bool {
	_, ok := parseAdminHash(value)
	return ok
}

// HashAdminPassword hashes a password for the admins config section, using the
// format of CouchDB: -pbkdf2-<derived key>,<salt>,<iterations>
func HashAdminPassword(password string) (string, error) {
	u := User{Password: password}
	if err := u.GeneratePBKDF2(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%s,%s,%d", adminHashPrefix, u.DerivedKey, u.Salt, u.Iterations), nil
}

// VerifyAdminPassword checks a password against a value created by
// HashAdminPassword. Values that aren't hashed never match.
func VerifyAdminPassword(value, password string) bool {
	u, ok := parseAdminHash(value)
	if !ok {
		return false
	}
	ok, err := u.VerifyPassword(password)
	return err == nil && ok
}

func parseAdminHash(value string) (*User, bool) {
	hash, ok := strings.CutPrefix(value, adminHashPrefix)
	if !ok {
		return nil, false
	}
	parts := strings.Split(hash, ",")
	if len(parts) != 3 || parts[0] == "" {
		return nil, false
	}
	iterations, err := strconv.Atoi(parts[2])
	if err != nil || iterations < 1 {
		return nil, false
	}
	return &User{DerivedKey: parts[0], Salt: parts[1], Iterations: iterations}, true
}

func ParseAdmins(admins string) (AdminUsers, error) {
	userParts := strings.Split(admins, ",")
	users := make(AdminUsers, len(userParts))
	if len(userParts) == 0 {
		return nil, fmt.Errorf("invalid admins string")
	}

	for i, userPart := range userParts {
		userPass := strings.Split(userPart, ":")
		if len(userPass) <= 1 {
			return nil, fmt.Errorf("invalid admins string part %d", i+1)
		}
		users[i].Username = userPass[0]
		users[i].Password = strings.Join(userPass[1:], ":")
	}

	return users, nil
}
