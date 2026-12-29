export const ME_QUERY = `
  query Me {
    me {
      id
      email
      firstName
      lastName
      isOwner
      scopes
      preferLanguage
      avatar
      hasPassword
      oidcIdentities {
        id
        idpName
        issuer
        subject
        email
      }
      roles {
        name
      }
      projects {
        projectID
        isOwner
        scopes
        effectiveScopes
        roles {
          name
        }
      }
    }
  }
`;

export const UPDATE_ME_MUTATION = `
  mutation UpdateMe($input: UpdateMeInput!) {
    updateMe(input: $input) {
      email
      firstName
      lastName
      isOwner
      preferLanguage
      avatar
    }
  }
`;

export const UPDATE_MY_PASSWORD_MUTATION = `
  mutation UpdateMyPassword($input: UpdateMyPasswordInput!) {
    updateMyPassword(input: $input)
  }
`;

export const UNLINK_OIDC_IDENTITY_MUTATION = `
  mutation UnlinkOIDCIdentity($id: ID!) {
    unlinkOIDCIdentity(id: $id)
  }
`;
