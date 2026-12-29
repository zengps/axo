import type { QueryClient } from '@tanstack/react-query';
import { create } from 'zustand';

export const ACCESS_TOKEN = 'axonhub_access_token';
const USER_INFO = 'axonhub_user_info';

interface Role {
  code: string;
  name: string;
}

interface Project {
  projectID: string;
  isOwner: boolean;
  scopes: string[];
  effectiveScopes?: string[];
  roles: Role[];
}

export interface AuthUser {
  id: string;
  email: string;
  firstName: string;
  lastName: string;
  isOwner: boolean;
  preferLanguage: string;
  avatar?: string;
  scopes: string[];
  roles: Role[];
  projects: Project[];
  oidcIdentities?: { id: string; idpName: string; issuer: string; subject: string; email: string }[];
  hasPassword?: boolean;
}

interface AuthState {
  auth: {
    user: AuthUser | null;
    setUser: (user: AuthUser | null) => void;
    accessToken: string;
    setAccessToken: (accessToken: string, rememberMe?: boolean) => void;
    resetAccessToken: () => void;
    reset: () => void;
  };
}

// Existing localStorage sessions stay persistent; new sign-ins choose their lifetime.
export const getTokenFromStorage = (): string => {
  try {
    return sessionStorage.getItem(ACCESS_TOKEN) || localStorage.getItem(ACCESS_TOKEN) || '';
    } catch (error) {
      return '';
    }
  };

export const setTokenToStorage = (token: string, rememberMe = true): void => {
  try {
    removeTokenFromStorage();
    removeUserFromStorage();
    (rememberMe ? localStorage : sessionStorage).setItem(ACCESS_TOKEN, token);
  } catch (error) {
  }
};

export const removeTokenFromStorage = (): void => {
  try {
    localStorage.removeItem(ACCESS_TOKEN);
    sessionStorage.removeItem(ACCESS_TOKEN);
  } catch (error) {
  }
};

const getUserFromStorage = (): AuthUser | null => {
  try {
    const storage = sessionStorage.getItem(ACCESS_TOKEN) ? sessionStorage : localStorage;
    const userStr = storage.getItem(ACCESS_TOKEN) ? storage.getItem(USER_INFO) : null;
    return userStr ? JSON.parse(userStr) : null;
  } catch (error) {
    return null;
  }
};

const setUserToStorage = (user: AuthUser | null): void => {
  try {
    if (user) {
      const storage = sessionStorage.getItem(ACCESS_TOKEN) ? sessionStorage : localStorage;
      storage.setItem(USER_INFO, JSON.stringify(user));
    } else {
      removeUserFromStorage();
    }
  } catch (error) {
  }
};

const removeUserFromStorage = (): void => {
  try {
    localStorage.removeItem(USER_INFO);
    sessionStorage.removeItem(USER_INFO);
  } catch (error) {
  }
};

export const useAuthStore = create<AuthState>()((set) => {
  const initToken = getTokenFromStorage();
  const initUser = getUserFromStorage();

  return {
    auth: {
      user: initUser,
      setUser: (user) =>
        set((state) => {
          setUserToStorage(user);
          return { ...state, auth: { ...state.auth, user } };
        }),
      accessToken: initToken,
      setAccessToken: (accessToken, rememberMe) =>
        set((state) => {
          setTokenToStorage(accessToken, rememberMe);
          return { ...state, auth: { ...state.auth, accessToken, user: null } };
        }),
      resetAccessToken: () =>
        set((state) => {
          removeTokenFromStorage();
          removeUserFromStorage();
          return { ...state, auth: { ...state.auth, accessToken: '', user: null } };
        }),
      reset: () =>
        set((state) => {
          removeTokenFromStorage();
          removeUserFromStorage();
          return {
            ...state,
            auth: { ...state.auth, user: null, accessToken: '' },
          };
        }),
    },
  };
});

// Queries such as ['me'] have stable keys. Evict them synchronously on a session
// change, but not when /me first populates (or refreshes) the current user.
export function clearCacheOnAuthChange(client: QueryClient) {
  return useAuthStore.subscribe(({ auth }, { auth: previous }) => {
    if (auth.accessToken !== previous.accessToken || (previous.user && auth.user?.id !== previous.user.id)) {
      client.clear();
    }
  });
}

// export const useAuth = () => useAuthStore((state) => state.auth)
