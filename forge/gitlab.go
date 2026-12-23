package forge

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	gl "gitlab.com/gitlab-org/api/client-go/v2"
	"ysun.co/miroir/config"
)

type glForge struct {
	c *gl.Client
}

func newGitlab(token, domain string) (*glForge, error) {
	c, err := gl.NewClient(token, gl.WithBaseURL("https://"+domain))
	if err != nil {
		return nil, fmt.Errorf("gitlab client: %w", err)
	}
	return &glForge{c: c}, nil
}

func glVis(v config.Visibility) *gl.VisibilityValue {
	if v == config.Public {
		return gl.Ptr(gl.PublicVisibility)
	}
	return gl.Ptr(gl.PrivateVisibility)
}

func (g *glForge) create(ctx context.Context, m Meta) error {
	desc := descOrEmpty(m.Desc)
	_, resp, err := g.c.Projects.CreateProject(&gl.CreateProjectOptions{
		Name:                 &m.Name,
		Description:          &desc,
		Visibility:           glVis(m.Vis),
		InitializeWithReadme: new(false),
	}, gl.WithContext(ctx))
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusBadRequest &&
			strings.Contains(err.Error(), "has already been taken") {
			return ErrExists
		}
		return err
	}
	return nil
}

func (g *glForge) update(ctx context.Context, user string, m Meta) error {
	pid := user + "/" + m.Name
	desc := descOrEmpty(m.Desc)
	_, _, err := g.c.Projects.EditProject(pid, &gl.EditProjectOptions{
		Name:        &m.Name,
		Description: &desc,
		Visibility:  glVis(m.Vis),
	}, gl.WithContext(ctx))
	return err
}

// gitlab returns 400 when archive/unarchive is a no-op
func glIsAlreadyArchived(resp *gl.Response, err error) bool {
	return resp != nil && resp.StatusCode == http.StatusBadRequest && err != nil &&
		(strings.Contains(err.Error(), "already archived") ||
			strings.Contains(err.Error(), "already unarchived"))
}

func (g *glForge) archive(ctx context.Context, user, name string, flag bool) error {
	pid := user + "/" + name
	if flag {
		_, resp, err := g.c.Projects.ArchiveProject(pid, gl.WithContext(ctx))
		if glIsAlreadyArchived(resp, err) {
			return nil
		}
		return err
	}
	_, resp, err := g.c.Projects.UnarchiveProject(pid, gl.WithContext(ctx))
	if glIsAlreadyArchived(resp, err) {
		return nil
	}
	return err
}

func (g *glForge) Sync(ctx context.Context, user string, m Meta) error {
	pid := user + "/" + m.Name
	proj, resp, err := g.c.Projects.GetProject(pid, nil, gl.WithContext(ctx))
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			if err := g.create(ctx, m); err != nil {
				return err
			}
			if m.Archived {
				return g.archive(ctx, user, m.Name, true)
			}
			return nil
		}
		return err
	}
	desc := descOrEmpty(m.Desc)
	if proj.Description != desc || proj.Visibility != *glVis(m.Vis) {
		// archived projects refuse visibility changes, unarchive before editing
		if proj.Archived {
			if err := g.archive(ctx, user, m.Name, false); err != nil {
				return err
			}
			proj.Archived = false
		}
		if err := g.update(ctx, user, m); err != nil {
			return err
		}
	}
	if proj.Archived != m.Archived {
		return g.archive(ctx, user, m.Name, m.Archived)
	}
	return nil
}
