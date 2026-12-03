package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ironpark/mako/internal/agent/decision"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var errDecisionPeer = errors.New("a node's provider keys are its own front-ends' alone")

func (d *Daemon) initDecisionStore(dir string, kc keychain.Keychain, note string) {
	if dir == "" {
		if cfgDir, err := config.Dir(); err == nil {
			dir = cfgDir
		}
	}
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	if d.vault == nil {
		d.vault = providervault.New(dir, kc, note)
	}
	if d.decisions == nil {
		d.decisions = decision.NewStoreWithVault(d.vault)
	}
}

func (d *Daemon) providerVaultLocked() *providervault.Vault {
	if d.vault == nil {
		dir := d.dir
		if dir == "" {
			if cfgDir, err := config.Dir(); err == nil {
				dir = cfgDir
			}
		}
		kc, why := keychain.System()
		note := ""
		if why != nil {
			note = why.Error()
		}
		d.vault = providervault.New(dir, kc, note)
	}
	return d.vault
}

func (d *Daemon) providerVault() *providervault.Vault {
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	return d.providerVaultLocked()
}

func (d *Daemon) decisionStore() *decision.Store {
	d.decisionsMu.Lock()
	defer d.decisionsMu.Unlock()
	if d.decisions == nil {
		d.decisions = decision.NewStoreWithVault(d.providerVaultLocked())
	}
	return d.decisions
}

func (d *Daemon) providersSnapshot() *protocol.Providers {
	store := d.decisionStore()
	vault := d.providerVault()
	cfg := d.decisionConfig()
	statuses := store.Vault.ListStatuses(cfg.Models)
	infos := make([]*protocol.ProviderInfo, 0, len(statuses)+1)
	for _, s := range statuses {
		infos = append(infos, &protocol.ProviderInfo{
			Id:           s.ID,
			Set:          s.Set,
			EnvSet:       s.EnvSet,
			DefaultModel: s.DefaultModel,
		})
	}
	// Anthropic is kept in the shared vault for lightweight text models without
	// being added to decision.Providers.
	_, antEnvOK := providervault.EnvKey(providervault.ProviderAnthropic)
	infos = append(infos, &protocol.ProviderInfo{
		Id:     providervault.ProviderAnthropic,
		Set:    vault.Has(providervault.ProviderAnthropic),
		EnvSet: antEnvOK,
	})
	secrets, note := vault.SecretStore()
	return &protocol.Providers{
		Providers:       infos,
		Secrets:         secrets,
		SecretsNote:     note,
		DefaultProvider: cfg.Provider,
		DefaultModel:    cfg.Model,
	}
}

func (d *Daemon) handleListProviders(_ context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	return stream.Send(protocol.TypeProviders, env.GetId(), d.providersSnapshot())
}

func (d *Daemon) handleProviderAction(_ context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	req, err := protocol.Body[*protocol.ProviderAction](env)
	if err != nil {
		return err
	}
	vault := d.providerVault()
	switch strings.ToLower(strings.TrimSpace(req.GetOp())) {
	case "set_key":
		p := providervault.NormalizeNamedProvider(req.GetProvider())
		if p == "" {
			return fmt.Errorf("unknown provider %q", req.GetProvider())
		}
		if err := vault.Set(p, req.GetValue()); err != nil {
			return err
		}
	case "clear_key":
		p := providervault.NormalizeNamedProvider(req.GetProvider())
		if p == "" {
			return fmt.Errorf("unknown provider %q", req.GetProvider())
		}
		if err := vault.Delete(p); err != nil {
			return err
		}
	case "set_defaults":
		prov := ""
		if raw := strings.TrimSpace(req.GetDefaultProvider()); raw != "" {
			prov = decision.NormalizeProvider(raw)
			if prov == "" {
				return fmt.Errorf("unknown provider %q", raw)
			}
		}
		next := d.decisionConfig()
		next.Provider = prov
		next.Model = strings.TrimSpace(req.GetDefaultModel())
		if pRaw := strings.TrimSpace(req.GetProvider()); pRaw != "" {
			p := decision.NormalizeProvider(pRaw)
			if p == "" {
				return fmt.Errorf("unknown provider %q", pRaw)
			}
			if val := strings.TrimSpace(req.GetValue()); val != "" {
				if next.Models == nil {
					next.Models = map[string]string{}
				}
				next.Models[p] = val
			} else if next.Models != nil {
				delete(next.Models, p)
			}
		}
		if err := d.setDecisionConfig(next); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown provider action %q", req.GetOp())
	}
	return stream.Send(protocol.TypeProviders, env.GetId(), d.providersSnapshot())
}

func (d *Daemon) handleRunDecision(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errDecisionPeer
	}
	req, err := protocol.Body[*protocol.RunDecision](env)
	if err != nil {
		return err
	}
	out, err := d.decisionStore().Evaluate(ctx, []byte(req.GetRequestJson()), d.decisionConfig())
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeDecisionResult, env.GetId(), &protocol.DecisionResult{
		ResponseJson: string(out),
	})
}
