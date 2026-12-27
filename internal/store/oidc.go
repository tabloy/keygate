package store

import (
	"context"
	"errors"

	"github.com/tabloy/keygate/internal/model"
)

var ErrOIDCIdentityLinked = errors.New("OIDC identity already belongs to another account")

func (s *Store) FindOIDCUser(ctx context.Context, issuer, subject string) (*model.User, error) {
	var account model.OAuthAccount
	if err := s.DB.NewSelect().Model(&account).
		Where("provider = ? AND provider_id = ?", "oidc:"+issuer, subject).Scan(ctx); err != nil {
		return nil, err
	}
	return s.FindUserByID(ctx, account.UserID)
}

// LinkOIDCIdentity keeps the first owner even if two link attempts race.
func (s *Store) LinkOIDCIdentity(ctx context.Context, issuer, subject string, user *model.User) error {
	account := &model.OAuthAccount{
		ID: newID(), UserID: user.ID, Provider: "oidc:" + issuer,
		ProviderID: subject, Email: user.Email,
	}
	if _, err := s.DB.NewInsert().Model(account).
		On("CONFLICT (provider, provider_id) DO NOTHING").Exec(ctx); err != nil {
		return err
	}
	owner, err := s.FindOIDCUser(ctx, issuer, subject)
	if err != nil {
		return err
	}
	if owner.ID != user.ID {
		return ErrOIDCIdentityLinked
	}
	return nil
}
