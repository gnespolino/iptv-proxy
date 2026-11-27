package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

type profileDTO struct {
	ID          int64            `json:"id"`
	Name        string           `json:"name"`
	Username    string           `json:"username"`
	HasPassword bool             `json:"has_password"`
	ListIDs     []catalog.ListID `json:"list_ids"`
	Enabled     bool             `json:"enabled"`
}

func toProfileDTO(p catalog.Profile) profileDTO {
	listIDs := p.ListIDs
	if listIDs == nil {
		listIDs = []catalog.ListID{}
	}
	return profileDTO{
		ID:          p.ID,
		Name:        p.Name,
		Username:    p.Username,
		HasPassword: p.Password != "",
		ListIDs:     listIDs,
		Enabled:     p.Enabled,
	}
}

type profileInput struct {
	Name     string           `json:"name"`
	Username string           `json:"username"`
	Password string           `json:"password"`
	ListIDs  []catalog.ListID `json:"list_ids"`
	Enabled  *bool            `json:"enabled"`
}

func validateProfileInput(in profileInput, requirePassword bool) error {
	if strings.TrimSpace(in.Name) == "" {
		return errors.New("name is required")
	}
	if strings.TrimSpace(in.Username) == "" {
		return errors.New("username is required")
	}
	if requirePassword && in.Password == "" {
		return errors.New("password is required")
	}
	return nil
}

func (a *api) findProfile(ctx context.Context, id int64) (catalog.Profile, error) {
	profiles, err := a.c.Store.Profiles(ctx)
	if err != nil {
		return catalog.Profile{}, err
	}
	for _, p := range profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return catalog.Profile{}, store.ErrNotFound
}

func (a *api) createProfile(ctx context.Context, in profileInput) (catalog.Profile, error) {
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	p := catalog.Profile{
		Name:     strings.TrimSpace(in.Name),
		Username: strings.TrimSpace(in.Username),
		Password: in.Password,
		ListIDs:  in.ListIDs,
		Enabled:  enabled,
	}
	id, err := a.c.Store.CreateProfile(ctx, p)
	if err != nil {
		return catalog.Profile{}, err
	}
	return a.findProfile(ctx, id)
}

func (a *api) updateProfile(ctx context.Context, id int64, in profileInput) (catalog.Profile, error) {
	existing, err := a.findProfile(ctx, id)
	if err != nil {
		return catalog.Profile{}, err
	}
	password := existing.Password
	if in.Password != "" {
		password = in.Password
	}
	enabled := existing.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	listIDs := existing.ListIDs
	if in.ListIDs != nil {
		listIDs = in.ListIDs
	}

	updated := catalog.Profile{
		ID:       existing.ID,
		Name:     strings.TrimSpace(in.Name),
		Username: strings.TrimSpace(in.Username),
		Password: password,
		ListIDs:  listIDs,
		Enabled:  enabled,
	}
	if err := a.c.Store.UpdateProfile(ctx, updated); err != nil {
		return catalog.Profile{}, err
	}
	return a.findProfile(ctx, updated.ID)
}

func (a *api) handleProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := a.c.Store.Profiles(r.Context())
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	out := make([]profileDTO, len(profiles))
	for i, p := range profiles {
		out[i] = toProfileDTO(p)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := a.findProfile(r.Context(), id)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProfileDTO(p))
}

func (a *api) handleCreateProfile(w http.ResponseWriter, r *http.Request) {
	var in profileInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := validateProfileInput(in, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := a.createProfile(r.Context(), in)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toProfileDTO(created))
}

func (a *api) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in profileInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := validateProfileInput(in, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	got, err := a.updateProfile(r.Context(), id, in)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProfileDTO(got))
}

func (a *api) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.c.Store.DeleteProfile(r.Context(), id); err != nil {
		a.writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
