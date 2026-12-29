import { useEffect } from 'react';
import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';
import { graphqlRequest } from '@/gql/graphql';
import { useMe } from '@/features/auth/data/auth';
import { useAuthStore } from '@/stores/authStore';
import { useProjectStore } from '@/stores/projectStore';

const myProjectSchema = z.object({
  id: z.string(),
  name: z.string(),
});

const MY_PROJECTS_QUERY = `
  query MyProjects {
    myProjects {
      id
      name
    }
  }
`;

export function useMyProjects() {
  const { accessToken, user } = useAuthStore((state) => state.auth);

  return useQuery({
    queryKey: ['myProjects', user?.id],
    queryFn: async () => {
      const data = await graphqlRequest<{ myProjects: z.infer<typeof myProjectSchema>[] }>(MY_PROJECTS_QUERY);
      return z.array(myProjectSchema).parse(data.myProjects);
    },
    enabled: !!accessToken,
    retry: false,
  });
}

export function useDefaultProject() {
  const { data: me } = useMe();
  const projectsQuery = useMyProjects();
  const selectedProjectId = useProjectStore((state) => state.selectedProjectId);
  const setSelectedProjectId = useProjectStore((state) => state.setSelectedProjectId);

  // Initialization creates "Default"; /me can supply its ID before the list finishes loading.
  const defaultProjectId =
    projectsQuery.data?.find((project) => project.name === 'Default')?.id ??
    projectsQuery.data?.[0]?.id ??
    me?.projects?.[0]?.projectID ??
    null;

  useEffect(() => {
    if (defaultProjectId && useProjectStore.getState().selectedProjectId !== defaultProjectId) {
      setSelectedProjectId(defaultProjectId);
    }
  }, [defaultProjectId, selectedProjectId, setSelectedProjectId]);

  return {
    ...projectsQuery,
    selectedProjectId: defaultProjectId === selectedProjectId ? selectedProjectId : null,
  };
}
