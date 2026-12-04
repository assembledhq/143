import { describe, it, expect, afterEach, vi } from 'vitest';
import { server } from '@/test/mocks/server';
import { http, HttpResponse } from 'msw';
import { api } from './api';
import { setActiveOrgId } from './active-org';

describe('api client', () => {
  afterEach(() => {
    setActiveOrgId(null);
  });

  it('rejects a legacy policy read that reports a revoked workspace without an org ID', async () => {
    setActiveOrgId('org-1');
    server.use(http.get('/api/v1/code-review-policies', () =>
      HttpResponse.json({ data: { config: {} } }, { headers: { 'X-Org-Membership-Revoked': '1' } }),
    ));
    await expect(api.codeReviews.getPolicy()).rejects.toMatchObject({
      organizationMembershipRevoked: true,
      code: 'ORG_MEMBERSHIP_REVOKED',
    });
  });

  describe('issues', () => {
    it('fetches issues list', async () => {
      const mockData = {
        data: [
          {
            id: 'issue-1',
            org_id: 'org-1',
            external_id: 'SENTRY-123',
            source: 'sentry',
            title: 'TypeError: Cannot read properties of undefined',
            status: 'open',
            first_seen_at: '2026-02-10T10:00:00Z',
            last_seen_at: '2026-02-17T08:00:00Z',
            occurrence_count: 142,
            affected_customer_count: 23,
            severity: 'critical',
            fingerprint: 'fp-abc123',
            created_at: '2026-02-10T10:00:00Z',
            updated_at: '2026-02-17T08:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/issues', () => {
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.issues.list();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('issue-1');
      expect(result.data[0].title).toBe('TypeError: Cannot read properties of undefined');
    });

    it('fetches issues with params', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/issues', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.issues.list({ status: 'open', severity: 'critical' });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('status')).toBe('open');
      expect(url.searchParams.get('severity')).toBe('critical');
    });

    it('fetches single issue', async () => {
      const mockIssue = {
        data: {
          id: 'id-1',
          org_id: 'org-1',
          external_id: 'SENTRY-999',
          source: 'sentry',
          title: 'A single issue',
          status: 'open',
          first_seen_at: '2026-02-10T10:00:00Z',
          last_seen_at: '2026-02-17T08:00:00Z',
          occurrence_count: 5,
          affected_customer_count: 1,
          severity: 'low',
          fingerprint: 'fp-xyz',
          created_at: '2026-02-10T10:00:00Z',
          updated_at: '2026-02-17T08:00:00Z',
        },
      };

      server.use(
        http.get('/api/v1/issues/:id', () => {
          return HttpResponse.json(mockIssue);
        }),
      );

      const result = await api.issues.get('id-1');
      expect(result.data.id).toBe('id-1');
      expect(result.data.title).toBe('A single issue');
    });
  });

  describe('code reviews', () => {
    it('sends the activity status for list and stats requests', async () => {
      const capturedUrls: string[] = [];
      server.use(
        http.get('/api/v1/code-reviews', ({ request }) => {
          capturedUrls.push(request.url);
          return HttpResponse.json({ data: [], meta: { total_count: 0 } });
        }),
        http.get('/api/v1/code-reviews/stats', ({ request }) => {
          capturedUrls.push(request.url);
          return HttpResponse.json({
            data: {
              reviews_completed: 0,
              automatically_approved: 0,
              needs_human_review: 0,
              median_turnaround_seconds: null,
            },
          });
        }),
      );

      await api.codeReviews.list({ activity_status: 'superseded', reason: 'blocking_findings' });
      await api.codeReviews.stats({ activity_status: 'current', reason: 'description_failed' });

      expect(capturedUrls).toHaveLength(2);
      expect(new URL(capturedUrls[0]).searchParams.get('activity_status')).toBe('superseded');
      expect(new URL(capturedUrls[1]).searchParams.get('activity_status')).toBe('current');
      expect(new URL(capturedUrls[0]).searchParams.get('reason')).toBe('blocking_findings');
      expect(new URL(capturedUrls[1]).searchParams.get('reason')).toBe('description_failed');
    });
  });

  describe('Slack integrations', () => {
    it('fetches Slack health', async () => {
      const health = {
        data: {
          installation: {
            id: 'install-1',
            org_id: 'org-1',
            integration_id: 'integration-1',
            team_id: 'T123',
            team_name: 'Acme',
            api_app_id: 'A123',
            bot_user_id: 'U143',
            bot_id: 'B143',
            scope: ['chat:write'],
            status: 'active',
            installed_at: '2026-06-01T00:00:00Z',
            created_at: '2026-06-01T00:00:00Z',
            updated_at: '2026-06-01T00:00:00Z',
          },
          required_scopes: ['chat:write'],
          missing_scopes: [],
          auth_ok: true,
          symptoms: [],
        },
      };

      server.use(http.get('/api/v1/integrations/slack/health', () => HttpResponse.json(health)));

      const result = await api.integrations.getSlackHealth();

      expect(result.data.installation.team_id).toBe('T123');
      expect(result.data.auth_ok).toBe(true);
    });

    it('patches Slack settings', async () => {
      let capturedBody: unknown;
      server.use(
        http.patch('/api/v1/integrations/slack/settings', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            data: {
              id: 'settings-1',
              org_id: 'org-1',
              slack_installation_id: 'install-1',
              default_repository_id: null,
              default_branch: 'main',
              routing_mode: 'start_work',
              response_visibility: 'thread',
              allowed_actions: ['session'],
              notification_preset: 'balanced',
              notification_subscriptions: {},
              active: true,
              created_at: '2026-06-01T00:00:00Z',
              updated_at: '2026-06-01T00:00:00Z',
            },
          });
        }),
      );

      const result = await api.integrations.updateSlackSettings({ routing_mode: 'start_work', default_branch: 'main' });

      expect(capturedBody).toEqual({ routing_mode: 'start_work', default_branch: 'main' });
      expect(result.data.routing_mode).toBe('start_work');
    });

    it('lists and patches Slack channels', async () => {
      let capturedChannelPatch: unknown;
      server.use(
        http.get('/api/v1/integrations/slack/channels', () =>
          HttpResponse.json({
            data: [
              {
                id: 'C123',
                name: 'eng',
                is_member: true,
                is_private: false,
                effective_settings: {
                  org_id: 'org-1',
                  slack_installation_id: 'install-1',
                  slack_team_id: 'T123',
                  slack_channel_id: 'C123',
                  default_repository_id: null,
                  default_branch: null,
                  routing_mode: 'auto',
                  response_visibility: 'thread',
                  allowed_actions: ['session'],
                  notification_preset: 'balanced',
                  notification_subscriptions: {},
                  has_channel_override: false,
                },
              },
            ],
          }),
        ),
        http.patch('/api/v1/integrations/slack/channels/:channelId', async ({ params, request }) => {
          capturedChannelPatch = { channelId: params.channelId, body: await request.json() };
          return HttpResponse.json({ data: { ok: true } });
        }),
      );

      const channels = await api.integrations.listSlackChannels();
      await api.integrations.updateSlackChannelSettings('C123', { routing_mode: 'answer_only' });

      expect(channels.data[0].id).toBe('C123');
      expect(capturedChannelPatch).toEqual({ channelId: 'C123', body: { routing_mode: 'answer_only' } });
    });

    it('lists upserts and deletes Slack user links', async () => {
      let capturedUpsert: unknown;
      let deletedID: string | undefined;
      server.use(
        http.get('/api/v1/integrations/slack/user-links', () =>
          HttpResponse.json({
            data: [
              {
                id: 'link-1',
                org_id: 'org-1',
                slack_installation_id: 'install-1',
                user_id: 'user-1',
                slack_team_id: 'T123',
                slack_user_id: 'U123',
                slack_display_name: 'Ada',
                source: 'admin_linked',
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          }),
        ),
        http.post('/api/v1/integrations/slack/user-links', async ({ request }) => {
          capturedUpsert = await request.json();
          return HttpResponse.json({ data: { id: 'link-2', slack_user_id: 'U456' } });
        }),
        http.delete('/api/v1/integrations/slack/user-links/:id', ({ params }) => {
          deletedID = String(params.id);
          return new HttpResponse(null, { status: 204 });
        }),
      );

      const links = await api.integrations.listSlackUserLinks();
      await api.integrations.upsertSlackUserLink({ user_id: 'user-2', slack_user_id: 'U456' });
      await api.integrations.deleteSlackUserLink('link-1');

      expect(links.data[0].slack_user_id).toBe('U123');
      expect(capturedUpsert).toEqual({ user_id: 'user-2', slack_user_id: 'U456' });
      expect(deletedID).toBe('link-1');
    });
  });

  describe('sessions', () => {
    it('fetches sessions list', async () => {
      const mockData = {
        data: [
          {
            id: 'session-1',
            primary_issue_id: 'issue-1',
            org_id: 'org-1',
            agent_type: 'claude_code',
            status: 'completed',
            autonomy_level: 'full',
            token_mode: 'standard',
            created_at: '2026-02-17T07:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/sessions', () => {
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.sessions.list();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('session-1');
      expect(result.data[0].primary_issue_id).toBe('issue-1');
      expect(result.data[0].status).toBe('completed');
    });

    it('fetches sessions with status filter', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/sessions', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.sessions.list({ status: 'completed' });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('status')).toBe('completed');
    });

    it('serializes multi-person session filters', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/sessions', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.sessions.list({ triggered_by_user_ids: ['user-1', 'user-2'] });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('triggered_by_user_ids')).toBe('user-1,user-2');
    });

    it('normalizes timeline payloads at the API boundary', async () => {
      server.use(
        http.get('/api/v1/sessions/:id/timeline', () => {
          return HttpResponse.json({
            data: [
              {
                kind: 'message',
                created_at: '2026-01-01T00:00:01Z',
                message: {
                  id: 1,
                  session_id: 'session-1',
                  org_id: 'org-1',
                  turn_number: 1,
                  role: 'user',
                  content: 'hello',
                },
              },
              {
                kind: 'log',
                created_at: '2026-01-01T00:00:02Z',
                log: {
                  id: 2,
                  session_id: 'session-1',
                  level: 'info',
                  message: 'working',
                  metadata: null,
                  turn_number: 1,
                },
              },
            ],
            meta: {},
          });
        }),
      );

      const result = await api.sessions.getTimeline('session-1');

      expect(result.data[0].message?.created_at).toBe('2026-01-01T00:00:01Z');
      expect(result.data[1].log?.created_at).toBe('2026-01-01T00:00:02Z');
    });

    it('fetches single session', async () => {
      const mockSession = {
        data: {
          id: 'session-abc',
          primary_issue_id: 'issue-1',
          org_id: 'org-1',
          agent_type: 'claude_code',
          status: 'running',
          autonomy_level: 'supervised',
          token_mode: 'standard',
          created_at: '2026-02-17T07:00:00Z',
        },
      };

      server.use(
        http.get('/api/v1/sessions/:id', () => {
          return HttpResponse.json(mockSession);
        }),
      );

      const result = await api.sessions.get('session-abc');
      expect(result.data.id).toBe('session-abc');
      expect(result.data.status).toBe('running');
    });

    it('bounds session file context requests with a short abort timeout', async () => {
      vi.useFakeTimers();
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((_input, init) => {
        const signal = init?.signal as AbortSignal | undefined;
        if (!signal) {
          return Promise.resolve(new Response(JSON.stringify({
            data: {
              lines: [],
              start_line: 0,
              end_line: 0,
              has_more_above: false,
              has_more_below: false,
              total_lines: 0,
            },
          }), { status: 200 }));
        }
        return new Promise<Response>((_resolve, reject) => {
          signal.addEventListener('abort', () => {
            reject(new DOMException('The operation was aborted.', 'AbortError'));
          });
        });
      });

      try {
        const request = api.sessions.getFileContext('session-abc', 'src/app.ts', 10, 0, 19);
        const caughtRequest = request.catch((err: unknown) => err);
        const signal = fetchSpy.mock.calls[0]?.[1]?.signal as AbortSignal | undefined;

        expect(signal).toBeInstanceOf(AbortSignal);
        expect(signal?.aborted).toBe(false);

        await vi.advanceTimersByTimeAsync(1_999);
        expect(signal?.aborted).toBe(false);

        await vi.advanceTimersByTimeAsync(1);
        expect(signal?.aborted).toBe(true);
        await expect(caughtRequest).resolves.toMatchObject({ name: 'AbortError' });
      } finally {
        fetchSpy.mockRestore();
        vi.useRealTimers();
      }
    });

    it('fetches session log detail by log id', async () => {
      let capturedUrl: string | undefined;
      const mockDetail = {
        data: {
          id: 42,
          session_id: 'session-abc',
          level: 'output',
          message: 'full output',
          metadata: { type: 'tool_result' },
          turn_number: 7,
          created_at: '2026-01-01T00:00:00Z',
          message_bytes: 11,
          message_chars: 11,
          message_truncated: false,
        },
      };

      server.use(
        http.get('/api/v1/sessions/:id/logs/:logId', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json(mockDetail);
        }),
      );

      const result = await api.sessions.getLogDetail('session-abc', 42);

      expect(result).toEqual(mockDetail);
      expect(capturedUrl).toBeDefined();
      expect(new URL(capturedUrl!).pathname).toBe('/api/v1/sessions/session-abc/logs/42');
    });

    it('fetches recoverable thread inbox entries', async () => {
      const mockEntries = {
        data: [
          {
            id: 'entry-1',
            org_id: 'org-1',
            session_id: 'session-abc',
            thread_id: 'thread-1',
            sequence_no: 12,
            message_id: 99,
            entry_type: 'user_message',
            payload: { content: 'Please continue' },
            delivery_state: 'dead_letter',
            delivery_attempts: 2,
            last_error: 'payload serialization failed',
            accepted_at: '2026-05-26T10:00:00Z',
            created_at: '2026-05-26T10:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/sessions/:id/threads/:threadId/inbox/recoverable', () => {
          return HttpResponse.json(mockEntries);
        }),
      );

      const result = await api.sessions.listRecoverableThreadInboxEntries('session-abc', 'thread-1');

      expect(result).toEqual(mockEntries);
    });

    it('retries a recoverable thread inbox entry', async () => {
      let capturedBody: unknown;
      const mockEntry = {
        data: {
          id: 'entry-1',
          org_id: 'org-1',
          session_id: 'session-abc',
          thread_id: 'thread-1',
          sequence_no: 12,
          message_id: 99,
          entry_type: 'user_message',
          payload: { content: 'Please continue' },
          delivery_state: 'pending',
          delivery_attempts: 0,
          accepted_at: '2026-05-26T10:00:00Z',
          created_at: '2026-05-26T10:00:00Z',
        },
      };

      server.use(
        http.post('/api/v1/sessions/:id/threads/:threadId/inbox/:entryId/retry', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json(mockEntry);
        }),
      );

      const result = await api.sessions.retryThreadInboxEntry('session-abc', 'thread-1', 'entry-1', { replayUnknownDelivery: true });

      expect(result).toEqual(mockEntry);
      expect(capturedBody).toEqual({ replay_unknown_delivery: true });
    });

    it('answers question with backend contract field', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/sessions/:id/questions/:qid/answer', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'q-1' } });
        }),
      );

      await api.sessions.answerQuestion('session-1', 'q-1', 'Try option B');
      expect(capturedBody).toEqual({ answer: 'Try option B' });
    });
  });

  describe('projects', () => {
    it('serializes multi-person project filters', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/projects', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.projects.list({ created_by_ids: ['user-1', 'user-2'] });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('created_by_ids')).toBe('user-1,user-2');
    });
  });

  describe('repositories', () => {
    it('fetches repositories list', async () => {
      const mockData = {
        data: [
          {
            id: 'repo-1',
            org_id: 'org-1',
            integration_id: 'int-1',
            github_id: 12345,
            full_name: 'org/repo',
            default_branch: 'main',
            private: false,
            clone_url: 'https://github.com/org/repo.git',
            installation_id: 100,
            status: 'active',
            settings: {},
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/repositories', () => {
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.repositories.list();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('repo-1');
      expect(result.data[0].full_name).toBe('org/repo');
    });

    it('fetches single repository', async () => {
      const mockRepo = {
        data: {
          id: 'repo-2',
          org_id: 'org-1',
          integration_id: 'int-1',
          github_id: 67890,
          full_name: 'org/another-repo',
          default_branch: 'main',
          private: true,
          clone_url: 'https://github.com/org/another-repo.git',
          installation_id: 100,
          status: 'active',
          settings: {},
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
        },
      };

      server.use(
        http.get('/api/v1/repositories/:id', () => {
          return HttpResponse.json(mockRepo);
        }),
      );

      const result = await api.repositories.get('repo-2');
      expect(result.data.id).toBe('repo-2');
      expect(result.data.full_name).toBe('org/another-repo');
    });

    it('deletes repository', async () => {
      let deleteCalled = false;

      server.use(
        http.delete('/api/v1/repositories/:id', ({ params }) => {
          deleteCalled = true;
          expect(params.id).toBe('repo-1');
          return HttpResponse.json({});
        }),
      );

      await api.repositories.delete('repo-1');
      expect(deleteCalled).toBe(true);
    });
  });

  describe('settings', () => {
    it('fetches settings', async () => {
      const mockSettings = {
        data: {
          id: 'org-1',
          name: 'Test Org',
          settings: { theme: 'dark' },
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
        },
      };

      server.use(
        http.get('/api/v1/settings', () => {
          return HttpResponse.json(mockSettings);
        }),
      );

      const result = await api.settings.get();
      expect(result.data.id).toBe('org-1');
      expect(result.data.name).toBe('Test Org');
    });

    it('waits for workspace selection before sending a settings PATCH', async () => {
      const writes: (string | null)[] = [];
      server.use(http.patch('/api/v1/settings', ({ request }) => {
        writes.push(request.headers.get('X-Active-Org-ID'));
        return HttpResponse.json({ data: { id: 'org-1' } });
      }));
      setActiveOrgId(null);
      await expect(api.settings.update({ name: 'Unscoped' })).rejects.toMatchObject({ code: 'WORKSPACE_SELECTION_REQUIRED' });
      expect(writes).toEqual([]);
      setActiveOrgId('org-1');
      await api.settings.update({ name: 'Scoped' });
      expect(writes).toEqual(['org-1']);
    });

    it('updates settings', async () => {
      setActiveOrgId('org-1');
      let capturedBody: unknown;

      server.use(
        http.patch('/api/v1/settings', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            data: {
              id: 'org-1',
              name: 'New Name',
                  settings: {},
              created_at: '2026-01-01T00:00:00Z',
              updated_at: '2026-01-01T00:00:00Z',
            },
          });
        }),
      );

      const result = await api.settings.update({ name: 'New Name' });
      expect(result.data.name).toBe('New Name');
      expect(capturedBody).toEqual({ name: 'New Name' });
    });
  });

  describe('team', () => {
    it('removes member when backend returns 204 no content', async () => {
      let deleteCalled = false;

      server.use(
        http.delete('/api/v1/team/members/:id', ({ params }) => {
          deleteCalled = true;
          expect(params.id).toBe('member-1');
          return new HttpResponse(null, { status: 204 });
        }),
      );

      await expect(api.team.removeMember('member-1')).resolves.toBeUndefined();
      expect(deleteCalled).toBe(true);
    });

    it('revokes invitation when backend returns 204 no content', async () => {
      let revokeCalled = false;

      server.use(
        http.delete('/api/v1/team/invitations/:id', ({ params }) => {
          revokeCalled = true;
          expect(params.id).toBe('inv-1');
          return new HttpResponse(null, { status: 204 });
        }),
      );

      await expect(api.team.revokeInvitation('inv-1')).resolves.toBeUndefined();
      expect(revokeCalled).toBe(true);
    });
  });

  describe('cli', () => {
    it('fetches an existing join token install command', async () => {
      let requestedID = '';

      server.use(
        http.get('/api/v1/org/join-tokens/:id/link', ({ params }) => {
          requestedID = String(params.id);
          return HttpResponse.json({
            data: {
              id: 'token-1',
              token_prefix: '143j_jD74XFTt',
              install_command: 'curl -fsSL https://143.example/install/143j_jD74XFTtabcdefghijkl | sh',
            },
          });
        }),
      );

      const result = await api.cli.getJoinTokenLink('token-1');

      expect(requestedID).toBe('token-1');
      expect(result.data.install_command).toBe('curl -fsSL https://143.example/install/143j_jD74XFTtabcdefghijkl | sh');
    });
  });

  describe('auth', () => {
    it('logout calls POST', async () => {
      let logoutCalled = false;

      server.use(
        http.post('/api/v1/auth/logout', () => {
          logoutCalled = true;
          return HttpResponse.json({});
        }),
      );

      await api.auth.logout();
      expect(logoutCalled).toBe(true);
    });

    it('merge-patches the typed session activity preference', async () => {
      let capturedBody: unknown;
      server.use(
        http.patch('/api/v1/auth/me/settings', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            data: {
              id: 'user-1',
              settings: { session_activity_detail: 'detailed' },
            },
          });
        }),
      );

      const result = await api.auth.updateSettings({ session_activity_detail: 'detailed' });

      expect(capturedBody).toEqual({ session_activity_detail: 'detailed' });
      expect(result.data.settings?.session_activity_detail).toBe('detailed');
    });
  });

  describe('priority', () => {
    it('fetches priority score for an issue', async () => {
      const mockPriority = {
        data: {
          id: 'ps-1',
          issue_id: 'issue-1',
          org_id: 'org-1',
          score: 85.5,
          customer_impact_score: 90,
          severity_score: 80,
          recency_score: 75,
          revenue_risk_score: 60,
          direction_alignment: 0.9,
          computed_at: '2026-02-17T08:00:00Z',
        },
      };

      server.use(
        http.get('/api/v1/issues/:issueId/priority', ({ params }) => {
          expect(params.issueId).toBe('issue-1');
          return HttpResponse.json(mockPriority);
        }),
      );

      const result = await api.priority.getForIssue('issue-1');
      expect(result.data.id).toBe('ps-1');
      expect(result.data.score).toBe(85.5);
    });

    it('fetches priority scores list', async () => {
      const mockData = {
        data: [
          {
            id: 'ps-1',
            issue_id: 'issue-1',
            org_id: 'org-1',
            score: 85.5,
            customer_impact_score: 90,
            severity_score: 80,
            recency_score: 75,
            revenue_risk_score: 60,
            direction_alignment: 0.9,
            computed_at: '2026-02-17T08:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/priority-scores', () => {
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.priority.list();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('ps-1');
      expect(result.data[0].score).toBe(85.5);
    });

    it('fetches priority scores with params', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/priority-scores', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.priority.list({ eligible_only: true, limit: 10 });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('eligible_only')).toBe('true');
      expect(url.searchParams.get('limit')).toBe('10');
    });
  });

  describe('integrations', () => {
    it('fetches integrations list', async () => {
      const mockData = {
        data: [
          {
            id: 'int-1',
            org_id: 'org-1',
            provider: 'github',
            status: 'active',
            last_synced_at: '2026-02-17T08:00:00Z',
            created_at: '2026-01-01T00:00:00Z',
          },
          {
            id: 'int-2',
            org_id: 'org-1',
            provider: 'sentry',
            status: 'active',
            created_at: '2026-01-15T00:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/integrations', () => {
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.integrations.list();
      expect(result.data).toHaveLength(2);
      expect(result.data[0].id).toBe('int-1');
      expect(result.data[0].provider).toBe('github');
      expect(result.data[1].provider).toBe('sentry');
    });

    it('connects PagerDuty and manages service repository mappings', async () => {
      let connectBody: Record<string, unknown> | undefined;
      let mappingBody: Record<string, unknown> | undefined;
      let sessionStartBody: Record<string, unknown> | undefined;
      let webhookSetupBody: Record<string, unknown> | undefined;

      server.use(
        http.get('/api/v1/integrations/pagerduty', () => {
          return HttpResponse.json({
            data: [
              {
                id: 'pd-1',
                org_id: 'org-1',
                integration_id: 'int-pd',
                status: 'active',
                account_subdomain: 'acme',
                default_repository_id: 'repo-1',
                writeback_enabled: true,
                connected_at: '2026-06-01T00:00:00Z',
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
        http.post('/api/v1/integrations/pagerduty/connect', async ({ request }) => {
          connectBody = (await request.json()) as Record<string, unknown>;
          return HttpResponse.json({
            data: {
              id: 'pd-1',
              org_id: 'org-1',
              integration_id: 'int-pd',
              status: 'active',
              account_subdomain: 'acme',
              default_repository_id: 'repo-1',
              writeback_enabled: true,
              connected_at: '2026-06-01T00:00:00Z',
              created_at: '2026-06-01T00:00:00Z',
              updated_at: '2026-06-01T00:00:00Z',
            },
          });
        }),
        http.post('/api/v1/integrations/pagerduty/test', ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('id')).toBe('pd-1');
          return HttpResponse.json({
            data: {
              integration: {
                id: 'pd-1',
                org_id: 'org-1',
                integration_id: 'int-pd',
                status: 'active',
                writeback_enabled: true,
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
              credential_configured: true,
              auth_ok: true,
              webhook_secret_configured: true,
              symptoms: [],
            },
          });
        }),
        http.get('/api/v1/integrations/pagerduty/services', ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('id')).toBe('pd-1');
          return HttpResponse.json({
            data: [
              {
                id: 'P123',
                summary: 'API',
                html_url: 'https://acme.pagerduty.com/service-directory/P123',
                escalation_policy: 'Core',
                team_ids: ['T1'],
              },
            ],
            meta: {},
          });
        }),
        http.get('/api/v1/integrations/pagerduty/webhook-setup', ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('id')).toBe('pd-1');
          return HttpResponse.json({
            data: {
              pagerduty_integration_id: 'pd-1',
              integration_id: 'int-pd',
              webhook_url:
                'https://api.143.dev/api/v1/webhooks/pagerduty?integration_id=int-pd&pagerduty_integration_id=pd-1',
              webhook_secret_configured: true,
            },
          });
        }),
        http.post('/api/v1/integrations/pagerduty/webhook-setup', async ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('id')).toBe('pd-1');
          webhookSetupBody = (await request.json()) as Record<string, unknown>;
          return HttpResponse.json(
            {
              data: {
                pagerduty_integration_id: 'pd-1',
                integration_id: 'int-pd',
                webhook_url:
                  'https://api.143.dev/api/v1/webhooks/pagerduty?integration_id=int-pd&pagerduty_integration_id=pd-1',
                webhook_secret_configured: true,
                webhook_subscription_id: 'PWEBHOOK',
                service_id: 'P123',
                events: ['incident.triggered', 'incident.resolved'],
              },
            },
            { status: 201 },
          );
        }),
        http.get('/api/v1/integrations/pagerduty/mappings', ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('integration_id')).toBe('pd-1');
          return HttpResponse.json({
            data: [
              {
                id: 'mapping-1',
                org_id: 'org-1',
                pagerduty_integration_id: 'pd-1',
                pagerduty_service_id: 'P123',
                pagerduty_service_name: 'API',
                repository_id: 'repo-1',
                base_branch: 'main',
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
        http.post('/api/v1/integrations/pagerduty/mappings', async ({ request }) => {
          mappingBody = (await request.json()) as Record<string, unknown>;
          return HttpResponse.json({
            data: {
              id: 'mapping-1',
              org_id: 'org-1',
              pagerduty_integration_id: 'pd-1',
              pagerduty_service_id: 'P123',
              pagerduty_service_name: 'API',
              repository_id: 'repo-1',
              base_branch: 'main',
              created_at: '2026-06-01T00:00:00Z',
              updated_at: '2026-06-01T00:00:00Z',
            },
          });
        }),
        http.get('/api/v1/integrations/pagerduty/incidents', ({ request }) => {
          const url = new URL(request.url);
          expect(url.searchParams.get('integration_id')).toBe('pd-1');
          expect(url.searchParams.get('status')).toBe('triggered');
          expect(url.searchParams.get('service_id')).toBe('P123');
          expect(url.searchParams.get('limit')).toBe('10');
          return HttpResponse.json({
            data: [
              {
                id: 'mirror-1',
                org_id: 'org-1',
                pagerduty_integration_id: 'pd-1',
                incident_id: 'PINCIDENT',
                title: 'API latency',
                status: 'triggered',
                assigned_user_ids: [],
                team_ids: ['T1'],
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
        http.get('/api/v1/integrations/pagerduty/incidents/:incidentId', ({ params }) => {
          expect(params.incidentId).toBe('PINCIDENT');
          return HttpResponse.json({
            data: {
              id: 'mirror-1',
              org_id: 'org-1',
              pagerduty_integration_id: 'pd-1',
              incident_id: 'PINCIDENT',
              title: 'API latency',
              status: 'triggered',
              assigned_user_ids: [],
              team_ids: ['T1'],
              created_at: '2026-06-01T00:00:00Z',
              updated_at: '2026-06-01T00:00:00Z',
            },
          });
        }),
        http.post('/api/v1/integrations/pagerduty/incidents/:incidentId/session', async ({ params, request }) => {
          expect(params.incidentId).toBe('PINCIDENT');
          sessionStartBody = (await request.json()) as Record<string, unknown>;
          return HttpResponse.json({
            data: {
              id: 'session-1',
              org_id: 'org-1',
              status: 'pending',
              created_at: '2026-06-01T00:00:00Z',
              updated_at: '2026-06-01T00:00:00Z',
            },
          });
        }),
      );

      const listResult = await api.integrations.listPagerDuty();
      expect(listResult.data[0].account_subdomain).toBe('acme');

      await api.integrations.connectPagerDuty({
        access_token: 'pd-token',
        webhook_secret: 'webhook-secret',
        account_subdomain: 'acme',
        oauth_mode: 'scoped',
        default_repository_id: 'repo-1',
        writeback_enabled: true,
      });
      expect(connectBody).toMatchObject({
        access_token: 'pd-token',
        webhook_secret: 'webhook-secret',
        account_subdomain: 'acme',
        oauth_mode: 'scoped',
        default_repository_id: 'repo-1',
        writeback_enabled: true,
      });

      const mappings = await api.integrations.listPagerDutyMappings('pd-1');
      expect(mappings.data[0].pagerduty_service_id).toBe('P123');

      const health = await api.integrations.testPagerDuty('pd-1');
      expect(health.data.auth_ok).toBe(true);

      const services = await api.integrations.listPagerDutyServices('pd-1');
      expect(services.data[0].id).toBe('P123');

      const setup = await api.integrations.getPagerDutyWebhookSetup('pd-1');
      expect(setup.data.webhook_secret_configured).toBe(true);

      const createdSetup = await api.integrations.createPagerDutyWebhookSetup(
        {
          service_id: 'P123',
          description: '143 API incidents',
          events: ['incident.triggered', 'incident.resolved'],
        },
        'pd-1',
      );
      expect(createdSetup.data.webhook_subscription_id).toBe('PWEBHOOK');
      expect(webhookSetupBody).toMatchObject({
        service_id: 'P123',
        description: '143 API incidents',
        events: ['incident.triggered', 'incident.resolved'],
      });

      await api.integrations.upsertPagerDutyMapping({
        pagerduty_integration_id: 'pd-1',
        pagerduty_service_id: 'P123',
        pagerduty_service_name: 'API',
        repository_id: 'repo-1',
        base_branch: 'main',
      });

      const incidents = await api.integrations.listPagerDutyIncidents({
        integration_id: 'pd-1',
        status: 'triggered',
        service_id: 'P123',
        limit: 10,
      });
      expect(incidents.data[0].incident_id).toBe('PINCIDENT');

      const incident = await api.integrations.getPagerDutyIncident('PINCIDENT', 'pd-1');
      expect(incident.data.title).toBe('API latency');

      const session = await api.integrations.startPagerDutyIncidentSession('PINCIDENT', {
        pagerduty_integration_id: 'pd-1',
        repository_id: 'repo-1',
        base_branch: 'main',
        message: 'Investigate',
      });
      expect(session.data.id).toBe('session-1');
      expect(sessionStartBody).toMatchObject({
        pagerduty_integration_id: 'pd-1',
        repository_id: 'repo-1',
        base_branch: 'main',
        message: 'Investigate',
      });
      expect(mappingBody).toMatchObject({
        pagerduty_integration_id: 'pd-1',
        pagerduty_service_id: 'P123',
        pagerduty_service_name: 'API',
        repository_id: 'repo-1',
        base_branch: 'main',
      });
    });
  });

  describe('automations', () => {
    it('lists and replaces generic event triggers', async () => {
      let replaceBody: unknown;

      server.use(
        http.get('/api/v1/automations/:id/event-triggers', ({ params }) => {
          expect(params.id).toBe('automation-1');
          return HttpResponse.json({
            data: [
              {
                id: 'trigger-1',
                org_id: 'org-1',
                automation_id: 'automation-1',
                provider: 'pagerduty',
                event_types: ['incident.triggered'],
                filter: { service_ids: ['P123'] },
                repository_id: 'repo-1',
                enabled: true,
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
        http.put('/api/v1/automations/:id/event-triggers', async ({ params, request }) => {
          expect(params.id).toBe('automation-1');
          replaceBody = await request.json();
          return HttpResponse.json({
            data: [
              {
                id: 'trigger-1',
                org_id: 'org-1',
                automation_id: 'automation-1',
                provider: 'pagerduty',
                event_types: ['incident.triggered'],
                filter: { service_ids: ['P123'] },
                repository_id: 'repo-1',
                enabled: true,
                created_at: '2026-06-01T00:00:00Z',
                updated_at: '2026-06-01T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
      );

      const triggers = await api.automations.listEventTriggers('automation-1');
      expect(triggers.data[0].provider).toBe('pagerduty');

      await api.automations.replaceEventTriggers('automation-1', [
        {
          provider: 'pagerduty',
          event_types: ['incident.triggered'],
          filter: { service_ids: ['P123'] },
          repository_id: 'repo-1',
          enabled: true,
        },
      ]);
      expect(replaceBody).toEqual([
        {
          provider: 'pagerduty',
          event_types: ['incident.triggered'],
          filter: { service_ids: ['P123'] },
          repository_id: 'repo-1',
          enabled: true,
        },
      ]);
    });

    it('lists structured decisions with outcome and PR filters', async () => {
      let capturedURL = '';
      server.use(
        http.get('/api/v1/automations/:id/decisions', ({ params, request }) => {
          expect(params.id).toBe('automation-1');
          capturedURL = request.url;
          return HttpResponse.json({ data: [], meta: { next_cursor: '' } });
        }),
      );

      const result = await api.automations.listDecisions('automation-1', {
        limit: 25,
        cursor: 'run-1',
        outcome: 'changes_requested',
        pr: '42',
      });

      const url = new URL(capturedURL);
      expect(url.searchParams.get('limit')).toBe('25');
      expect(url.searchParams.get('cursor')).toBe('run-1');
      expect(url.searchParams.get('outcome')).toBe('changes_requested');
      expect(url.searchParams.get('pr')).toBe('42');
      expect(result.data).toEqual([]);
    });

    it('gets structured decision totals', async () => {
      server.use(
        http.get('/api/v1/automations/:id/decision-stats', ({ params }) => {
          expect(params.id).toBe('automation-1');
          return HttpResponse.json({
            data: {
              unique_pull_requests: 2,
              unique_revisions: 3,
              total_runs: 4,
              evaluating: 0,
              passed: 1,
              changes_requested: 1,
              advisory: 0,
              not_applicable: 0,
              outcome_not_reported: 1,
              execution_failed: 0,
            },
          });
        }),
      );

      const result = await api.automations.decisionStats('automation-1');
      expect(result.data.unique_revisions).toBe(3);
      expect(result.data.changes_requested).toBe(1);
    });
  });

  describe('memories', () => {
    it('fetches memories by repo', async () => {
      const mockData = {
        data: [
          {
            id: 'rp-1',
            org_id: 'org-1',
            repo: 'org/repo',
            rule: 'Always use error boundaries',
            category: 'error-handling',
            source_comment_ids: ['comment-1', 'comment-2'],
            occurrence_count: 5,
            status: 'active',
            manually_curated: false,
            active: true,
            scope: 'repo',
            source: 'review',
            times_reinforced: 5,
            created_at: '2026-02-01T00:00:00Z',
          },
        ],
        meta: {},
      };

      server.use(
        http.get('/api/v1/memories/:owner/:repo', ({ params }) => {
          expect(params.owner).toBe('org');
          expect(params.repo).toBe('repo');
          return HttpResponse.json(mockData);
        }),
      );

      const result = await api.memories.listByRepo('org/repo');
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('rp-1');
      expect(result.data[0].rule).toBe('Always use error boundaries');
    });

    it('fetches memories with params', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/memories/:owner/:repo', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.memories.listByRepo('org/repo', { status: 'active', cursor: 'abc' });

      expect(capturedUrl).toBeDefined();
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('status')).toBe('active');
      expect(url.searchParams.get('cursor')).toBe('abc');
    });
  });

  describe('auth - email login and register', () => {
    it('loginEmail sends credentials', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/auth/login', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: '1', email: 'a@b.com' } });
        }),
      );

      await api.auth.loginEmail('a@b.com', 'pass123');
      expect(capturedBody).toEqual({ email: 'a@b.com', password: 'pass123' });
    });

    it('register sends user details', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/auth/register', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: '1', email: 'a@b.com' } });
        }),
      );

      await api.auth.register('a@b.com', 'pass', 'Test User');
      expect(capturedBody).toEqual({ email: 'a@b.com', password: 'pass', name: 'Test User' });
    });

    it('register includes invitation when provided', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/auth/register', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: '1' } });
        }),
      );

      await api.auth.register('a@b.com', 'pass', 'Test', 'inv-1');
      expect(capturedBody).toEqual({ email: 'a@b.com', password: 'pass', name: 'Test', invitation: 'inv-1' });
    });

    it('claimInvitation posts the invitation token', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/invitations/claim', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { org_id: 'org-2', role: 'member' } });
        }),
      );

      const result = await api.auth.claimInvitation('invite-123');

      expect(capturedBody).toEqual({ token: 'invite-123' });
      expect(result.data).toEqual({ org_id: 'org-2', role: 'member' });
    });

    it('auth providers fetches provider info', async () => {
      server.use(
        http.get('/api/v1/auth/providers', () => {
          return HttpResponse.json({ data: { github: true, google: false, email: true, demo: false } });
        }),
      );

      const result = await api.auth.providers();
      expect(result.data.github).toBe(true);
    });
  });

  describe('codexAuth', () => {
    it('initiates device auth', async () => {
      server.use(
        http.post('/api/v1/settings/codex-auth/initiate', () => {
          return HttpResponse.json({
            data: { user_code: 'CODE', verification_uri: 'https://example.com', expires_in: 600 },
          });
        }),
      );

      const result = await api.codexAuth.initiate();
      expect(result.data.user_code).toBe('CODE');
    });

    it('fetches auth status', async () => {
      server.use(
        http.get('/api/v1/settings/codex-auth/status', () => {
          return HttpResponse.json({ data: { status: 'completed' } });
        }),
      );

      const result = await api.codexAuth.status();
      expect(result.data.status).toBe('completed');
    });

    it('disconnects codex auth', async () => {
      let called = false;

      server.use(
        http.post('/api/v1/settings/codex-auth/disconnect', () => {
          called = true;
          return HttpResponse.json({});
        }),
      );

      await api.codexAuth.disconnectAll();
      expect(called).toBe(true);
    });
  });

  describe('sessions - createPR', () => {
    it('creates PR and returns queued status', async () => {
      let capturedUrl: string | undefined;
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/sessions/:id/pr', async ({ request }) => {
          capturedUrl = request.url;
          capturedBody = await request.json();
          return HttpResponse.json({ status: 'queued' }, { status: 202 });
        }),
      );

      const result = await api.sessions.createPR('session-abc', { draft: true, authorMode: 'user', resumeToken: 'resume-123', mergeWhenReady: true });
      expect(result.status).toBe('queued');
      expect(capturedUrl).toContain('/api/v1/sessions/session-abc/pr');
      expect(capturedBody).toEqual({ draft: true, author_mode: 'user', resume_token: 'resume-123', merge_when_ready: true });
    });

    it('targets the selected pull request slot', async () => {
      let capturedUrl = '';
      server.use(
        http.post('/api/v1/sessions/:id/pr', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ status: 'queued' }, { status: 202 });
        }),
      );

      await api.sessions.createPR('session-abc', { changesetId: 'changeset-2' });
      expect(capturedUrl).toContain('changeset_id=changeset-2');
    });

    it('throws on conflict when PR already exists', async () => {
      server.use(
        http.post('/api/v1/sessions/:id/pr', () => {
          return HttpResponse.json(
            { error: { code: 'PR_EXISTS', message: 'a pull request already exists for this session' } },
            { status: 409 },
          );
        }),
      );

      await expect(api.sessions.createPR('session-abc')).rejects.toThrow('a pull request already exists for this session');
    });

    it('surfaces auth intercept details', async () => {
      server.use(
        http.post('/api/v1/sessions/:id/pr', () => {
          return HttpResponse.json(
            {
              error: {
                code: 'GITHUB_PR_AUTHORSHIP_REQUIRED',
                message: 'Authorize GitHub to create this pull request as you.',
                details: {
                  connect_url: '/api/v1/users/me/github/connect?flow=pr_authorship',
                  resume_token: 'resume-123',
                  can_fallback_to_app: true,
                },
              },
            },
            { status: 409 },
          );
        }),
      );

      await expect(api.sessions.createPR('session-abc')).rejects.toMatchObject({
        code: 'GITHUB_PR_AUTHORSHIP_REQUIRED',
        details: expect.objectContaining({
          connect_url: '/api/v1/users/me/github/connect?flow=pr_authorship',
          resume_token: 'resume-123',
        }),
      });
    });
  });

  describe('sessions - changesets', () => {
    it('lists, creates, updates, assigns, and selects pull request slots', async () => {
      const calls: string[] = [];
      server.use(
        http.get('/api/v1/sessions/:id/changesets', ({ request }) => {
          calls.push(new URL(request.url).pathname);
          return HttpResponse.json({ data: [], meta: {} });
        }),
        http.post('/api/v1/sessions/:id/changesets', async ({ request }) => {
          calls.push(JSON.stringify(await request.json()));
          return HttpResponse.json({ data: { id: 'changeset-2' } }, { status: 201 });
        }),
        http.patch('/api/v1/sessions/:id/changesets/:changesetId', async ({ request }) => {
          calls.push(JSON.stringify(await request.json()));
          return HttpResponse.json({ data: { id: 'changeset-2' } });
        }),
        http.get('/api/v1/sessions/:id/pr', ({ request }) => {
          calls.push(new URL(request.url).search);
          return HttpResponse.json({ data: null });
        }),
      );

      await api.sessions.listChangesets('session-1');
      await api.sessions.createChangeset('session-1', { title: 'API', summary: 'Endpoints' });
      await api.sessions.updateChangeset('session-1', 'changeset-2', { title: 'API integration' });
      await api.sessions.getPR('session-1', 'changeset-2');

      expect(calls).toEqual([
        '/api/v1/sessions/session-1/changesets',
        JSON.stringify({ title: 'API', summary: 'Endpoints' }),
        JSON.stringify({ title: 'API integration' }),
        '?changeset_id=changeset-2',
      ]);
    });
  });

  describe('sessions - createBranch', () => {
    it('creates a branch and returns queued status', async () => {
      let capturedUrl: string | undefined;
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/sessions/:id/branch', async ({ request }) => {
          capturedUrl = request.url;
          capturedBody = await request.json();
          return HttpResponse.json({ status: 'queued' }, { status: 202 });
        }),
      );

      const result = await api.sessions.createBranch('session-abc', { authorMode: 'user', resumeToken: 'resume-123' });
      expect(result.status).toBe('queued');
      expect(capturedUrl).toContain('/api/v1/sessions/session-abc/branch');
      expect(capturedBody).toEqual({ author_mode: 'user', resume_token: 'resume-123' });
    });
  });

  describe('issues - triggerFix', () => {
    it('triggers fix for an issue', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/issues/:id/fix', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'run-1' } });
        }),
      );

      await api.issues.triggerFix('issue-1', {
        agent_type: 'codex',
        autonomy_level: 'full',
        message: 'Prioritize the mobile checkout notes.',
      });
      expect(capturedBody).toEqual({
        agent_type: 'codex',
        autonomy_level: 'full',
        message: 'Prioritize the mobile checkout notes.',
      });
    });
  });

  describe('team - additional methods', () => {
    it('lists team members', async () => {
      server.use(
        http.get('/api/v1/team/members', () => {
          return HttpResponse.json({ data: [{ id: 'u-1', name: 'Alice' }], meta: {} });
        }),
      );

      const result = await api.team.listMembers();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].name).toBe('Alice');
    });

    it('changes member role', async () => {
      let capturedBody: unknown;

      server.use(
        http.patch('/api/v1/team/members/:id/role', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'u-1', role: 'admin' } });
        }),
      );

      await api.team.changeRole('u-1', 'admin');
      expect(capturedBody).toEqual({ role: 'admin' });
    });

    it('lists invitations', async () => {
      server.use(
        http.get('/api/v1/team/invitations', () => {
          return HttpResponse.json({ data: [{ id: 'inv-1', email: 'bob@test.com' }], meta: {} });
        }),
      );

      const result = await api.team.listInvitations();
      expect(result.data).toHaveLength(1);
    });

    it('creates invitation', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/team/invitations', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'inv-new', email: 'bob@test.com' } });
        }),
      );

      await api.team.createInvitation({ email: 'bob@test.com', role: 'member' });
      expect(capturedBody).toEqual({ email: 'bob@test.com', role: 'member' });
    });
  });

  describe('memories - updateStatus and updateRule', () => {
    it('updates memory status', async () => {
      let capturedBody: unknown;

      server.use(
        http.patch('/api/v1/memories/:id', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'rp-1', status: 'dismissed' } });
        }),
      );

      await api.memories.updateStatus('rp-1', 'dismissed');
      expect(capturedBody).toEqual({ status: 'dismissed' });
    });

    it('updates memory rule with PUT', async () => {
      let capturedBody: unknown;
      let capturedMethod: string | undefined;

      server.use(
        http.put('/api/v1/memories/:id', async ({ request }) => {
          capturedBody = await request.json();
          capturedMethod = request.method;
          return HttpResponse.json({ data: { id: 'rp-1', rule: 'new rule' } });
        }),
      );

      await api.memories.updateRule('rp-1', 'new rule');
      expect(capturedBody).toEqual({ rule: 'new rule' });
      expect(capturedMethod).toBe('PUT');
    });
  });

  describe('reviewComments', () => {
    it('lists review comments', async () => {
      server.use(
        http.get('/api/v1/review-comments', () => {
          return HttpResponse.json({ data: [{ id: 'rc-1' }], meta: {} });
        }),
      );

      const result = await api.reviewComments.list();
      expect(result.data).toHaveLength(1);
    });

    it('lists review comments with params', async () => {
      let capturedUrl: string | undefined;

      server.use(
        http.get('/api/v1/review-comments', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );

      await api.reviewComments.list({ pull_request_id: 'pr-1', filter_status: 'pending', cursor: 'c1' });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('pull_request_id')).toBe('pr-1');
      expect(url.searchParams.get('filter_status')).toBe('pending');
      expect(url.searchParams.get('cursor')).toBe('c1');
    });
  });

  describe('priority - additional methods', () => {
    it('fetches complexity estimate for an issue', async () => {
      server.use(
        http.get('/api/v1/issues/:issueId/complexity', () => {
          return HttpResponse.json({ data: { issue_id: 'issue-1', estimate: 'medium' } });
        }),
      );

      const result = await api.priority.getComplexity('issue-1');
      expect(result.data.issue_id).toBe('issue-1');
    });

    it('reprioritizes an issue', async () => {
      let called = false;

      server.use(
        http.post('/api/v1/issues/:issueId/reprioritize', () => {
          called = true;
          return HttpResponse.json({});
        }),
      );

      await api.priority.reprioritize('issue-1');
      expect(called).toBe(true);
    });
  });

  describe('error handling', () => {
    it('throws ApiError on non-ok response', async () => {
      server.use(
        http.get('/api/v1/issues', () => {
          return HttpResponse.json(
            { error: { code: 'BAD_REQUEST', message: 'bad request' } },
            { status: 400 },
          );
        }),
      );

      await expect(api.issues.list()).rejects.toThrow('bad request');

      try {
        await api.issues.list();
      } catch (err: unknown) {
        const error = err as { name: string; code: string; message: string; status: number };
        expect(error.name).toBe('ApiError');
        expect(error.code).toBe('BAD_REQUEST');
        expect(error.message).toBe('bad request');
        expect(error.status).toBe(400);
      }
    });

    it('handles non-JSON error response', async () => {
      server.use(
        http.get('/api/v1/issues', () => {
          return new HttpResponse('Internal Server Error', {
            status: 500,
            headers: { 'Content-Type': 'text/plain' },
          });
        }),
      );

      await expect(api.issues.list()).rejects.toThrow();

      try {
        await api.issues.list();
      } catch (err: unknown) {
        const error = err as { name: string; code: string };
        expect(error.name).toBe('ApiError');
        expect(error.code).toBe('UNKNOWN');
      }
    });
  });

  describe('codingCredentials', () => {
    it('lists credentials for the requested scope', async () => {
      let capturedScope: string | null = null;

      server.use(
        http.get('/api/v1/coding-credentials', ({ request }) => {
          capturedScope = new URL(request.url).searchParams.get('scope');
          return HttpResponse.json({
            data: [
              {
                id: 'cc-1',
                org_id: 'org-1',
                user_id: 'user-1',
                scope: 'personal',
                priority: 1,
                agent: 'claude_code',
                auth_type: 'subscription',
                provider: 'anthropic_subscription',
                label: 'Personal Claude',
                status: 'healthy',
                is_default: true,
                created_at: '2026-03-20T00:00:00Z',
                updated_at: '2026-03-20T00:00:00Z',
              },
            ],
            meta: {},
          });
        }),
      );

      const result = await api.codingCredentials.list('resolved');
      expect(capturedScope).toBe('resolved');
      expect(result.data).toHaveLength(1);
      expect(result.data[0].provider).toBe('anthropic_subscription');
      expect(result.data[0].scope).toBe('personal');
    });

    it('creates a credential and returns the unwrapped row', async () => {
      let capturedBody: unknown;

      server.use(
        http.post('/api/v1/coding-credentials', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            id: 'cc-2',
            org_id: 'org-1',
            scope: 'org',
            priority: 1,
            agent: 'codex',
            auth_type: 'api_key',
            provider: 'openai',
            label: 'Codex API key',
            status: 'healthy',
            is_default: true,
            created_at: '2026-03-20T00:00:00Z',
            updated_at: '2026-03-20T00:00:00Z',
          });
        }),
      );

      const created = await api.codingCredentials.create({
        scope: 'org',
        agent: 'codex',
        auth_type: 'api_key',
        label: 'Codex API key',
        api_key: 'sk-test',
      });
      expect(capturedBody).toEqual({
        scope: 'org',
        agent: 'codex',
        auth_type: 'api_key',
        label: 'Codex API key',
        api_key: 'sk-test',
      });
      expect(created.id).toBe('cc-2');
    });

    it('deletes a credential within the requested scope', async () => {
      let capturedScope: string | null = null;
      let capturedId: string | undefined;

      server.use(
        http.delete('/api/v1/coding-credentials/:id', ({ request, params }) => {
          capturedScope = new URL(request.url).searchParams.get('scope');
          capturedId = params.id as string;
          return new HttpResponse(null, { status: 204 });
        }),
      );

      await api.codingCredentials.delete('cc-1', 'org');
      expect(capturedId).toBe('cc-1');
      expect(capturedScope).toBe('org');
    });

    it('reorders a scope stack with ordered ids', async () => {
      let capturedBody: unknown;

      server.use(
        http.patch('/api/v1/coding-credentials/reorder', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { reordered: true } });
        }),
      );

      await api.codingCredentials.reorder('org', ['cc-2', 'cc-1']);
      expect(capturedBody).toEqual({ scope: 'org', ordered_ids: ['cc-2', 'cc-1'] });
    });

    it('reads stack settings for a scope', async () => {
      let capturedScope: string | null = null;

      server.use(
        http.get('/api/v1/coding-credentials/stack-settings', ({ request }) => {
          capturedScope = new URL(request.url).searchParams.get('scope');
          return HttpResponse.json({ data: { scope: 'org', distribution: 'spread' } });
        }),
      );

      const result = await api.codingCredentials.getStackSettings('org');
      expect(capturedScope).toBe('org');
      expect(result.data).toEqual({ scope: 'org', distribution: 'spread' });
    });

    it('updates the stack distribution for a scope', async () => {
      let capturedBody: unknown;

      server.use(
        http.patch('/api/v1/coding-credentials/stack-settings', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { scope: 'personal', distribution: 'spread' } });
        }),
      );

      const result = await api.codingCredentials.updateStackSettings({ scope: 'personal', distribution: 'spread' });
      expect(capturedBody).toEqual({ scope: 'personal', distribution: 'spread' });
      expect(result.data).toEqual({ scope: 'personal', distribution: 'spread' });
    });
  });

  describe('uploads', () => {
    it('sends the active org header on uploads', async () => {
      setActiveOrgId('org-switched');

      let capturedHeader: string | null = null;

      server.use(
        http.post('/api/v1/uploads', ({ request }) => {
          capturedHeader = request.headers.get('X-Active-Org-ID');
          return HttpResponse.json({
            url: '/api/v1/uploads/files/org-switched/2026-04/test.txt',
            file_name: 'test.txt',
            content_type: 'text/plain',
          });
        }),
      );

      const file = new File(['hello'], 'test.txt', { type: 'text/plain' });
      await api.uploads.upload(file);

      expect(capturedHeader).toBe('org-switched');
    });
  });

  // These tests must be last because they modify window.location
  describe('auth - browser redirects', () => {
    const originalLocation = window.location;

    afterEach(() => {
      Object.defineProperty(window, 'location', {
        value: originalLocation,
        writable: true,
        configurable: true,
      });
    });

    it('login redirects to GitHub OAuth', () => {
      const loc = { href: '', pathname: '/overview' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.auth.login();
      expect(loc.href).toBe('/api/v1/auth/github/login?return_to=%2Foverview');
    });

    it('login passes invitation param', () => {
      const loc = { href: '', pathname: '/integrations' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.auth.login('invite-123');
      expect(loc.href).toBe('/api/v1/auth/github/login?invitation=invite-123&return_to=%2Fintegrations');
    });

    it('loginGoogle redirects to Google OAuth', () => {
      const loc = { href: '', pathname: '/overview' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.auth.loginGoogle();
      expect(loc.href).toBe('/api/v1/auth/google/login?return_to=%2Foverview');
    });

    it('loginGoogle passes invitation param', () => {
      const loc = { href: '', pathname: '/integrations' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.auth.loginGoogle('inv-456');
      expect(loc.href).toBe('/api/v1/auth/google/login?invitation=inv-456&return_to=%2Fintegrations');
    });

    it('loginSentry redirects to backend Sentry OAuth start', () => {
      const loc = { href: '' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.auth.loginSentry();
      expect(loc.href).toBe('/api/v1/integrations/sentry/login');
    });

    it('integration loginSentry redirects to backend Sentry OAuth start', () => {
      const loc = { href: '' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.integrations.loginSentry();
      expect(loc.href).toBe('/api/v1/integrations/sentry/login');
    });

    it('loginLinear redirects to backend Linear OAuth start', () => {
      const loc = { href: '' };
      Object.defineProperty(window, 'location', {
        value: loc,
        writable: true,
        configurable: true,
      });

      api.integrations.loginLinear();
      expect(loc.href).toBe('/api/v1/integrations/linear/login');
    });
  });

  describe('evals', () => {
    it('lists tasks without params', async () => {
      server.use(
        http.get('/api/v1/evals/tasks', () => {
          return HttpResponse.json({ data: [{ id: 'task-1', name: 'Test task' }], meta: {} });
        }),
      );
      const result = await api.evals.listTasks();
      expect(result.data).toHaveLength(1);
      expect(result.data[0].id).toBe('task-1');
    });

    it('lists tasks with filter params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/evals/tasks', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );
      await api.evals.listTasks({ source: 'manual', complexity: 'simple', tags: 'unit,e2e' });
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('source')).toBe('manual');
      expect(url.searchParams.get('complexity')).toBe('simple');
      expect(url.searchParams.get('tags')).toBe('unit,e2e');
    });

    it('gets a single task', async () => {
      server.use(
        http.get('/api/v1/evals/tasks/:id', ({ params }) => {
          return HttpResponse.json({ data: { id: params.id, name: 'Task A' } });
        }),
      );
      const result = await api.evals.getTask('task-42');
      expect(result.data.id).toBe('task-42');
    });

    it('creates a task', async () => {
      let capturedBody: unknown;
      server.use(
        http.post('/api/v1/evals/tasks', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { id: 'new-task', name: 'Created' } });
        }),
      );
      const body = {
        repo_id: 'r-1',
        name: 'Created',
        description: 'desc',
        base_commit_sha: 'abc123',
        issue_description: 'Fix bug',
        scoring_criteria: [],
        pass_threshold: 0.7,
        complexity: 'moderate',
      };
      const result = await api.evals.createTask(body);
      expect(result.data.id).toBe('new-task');
      expect(capturedBody).toMatchObject({ name: 'Created', repo_id: 'r-1' });
    });

    it('updates a task', async () => {
      server.use(
        http.patch('/api/v1/evals/tasks/:id', () => {
          return HttpResponse.json({ data: { id: 'task-1', name: 'Updated' } });
        }),
      );
      const result = await api.evals.updateTask('task-1', { name: 'Updated' });
      expect(result.data.name).toBe('Updated');
    });

    it('archives a task', async () => {
      let deleteCalled = false;
      server.use(
        http.delete('/api/v1/evals/tasks/:id', () => {
          deleteCalled = true;
          return new HttpResponse(null, { status: 204 });
        }),
      );
      await api.evals.archiveTask('task-1');
      expect(deleteCalled).toBe(true);
    });

    it('starts a run', async () => {
      server.use(
        http.post('/api/v1/evals/tasks/:taskId/runs', () => {
          return HttpResponse.json({ data: { id: 'run-1', status: 'pending' } });
        }),
      );
      const result = await api.evals.startRun('task-1', { model: 'claude-sonnet-4-6' });
      expect(result.data.id).toBe('run-1');
    });

    it('lists runs without params', async () => {
      server.use(
        http.get('/api/v1/evals/tasks/:taskId/runs', () => {
          return HttpResponse.json({ data: [{ id: 'run-1' }], meta: {} });
        }),
      );
      const result = await api.evals.listRuns('task-1');
      expect(result.data).toHaveLength(1);
    });

    it('lists runs with params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/evals/tasks/:taskId/runs', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );
      await api.evals.listRuns('task-1', { limit: 10, cursor: 'abc' });
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('limit')).toBe('10');
      expect(url.searchParams.get('cursor')).toBe('abc');
    });

    it('gets a single run', async () => {
      server.use(
        http.get('/api/v1/evals/runs/:id', () => {
          return HttpResponse.json({ data: { id: 'run-1', status: 'completed' } });
        }),
      );
      const result = await api.evals.getRun('run-1');
      expect(result.data.id).toBe('run-1');
    });

    it('lists batches without params', async () => {
      server.use(
        http.get('/api/v1/evals/batch', () => {
          return HttpResponse.json({ data: [{ id: 'b-1' }], meta: {} });
        }),
      );
      const result = await api.evals.listBatches();
      expect(result.data).toHaveLength(1);
    });

    it('lists batches with params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/evals/batch', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: {} });
        }),
      );
      await api.evals.listBatches({ limit: 5 });
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('limit')).toBe('5');
    });

    it('starts a batch', async () => {
      server.use(
        http.post('/api/v1/evals/batch', () => {
          return HttpResponse.json({ data: { id: 'b-1', status: 'pending' } });
        }),
      );
      const result = await api.evals.startBatch({
        name: 'Batch 1',
        task_ids: ['t-1'],
        configs: [{ model: 'claude-sonnet-4-6' }],
      });
      expect(result.data.id).toBe('b-1');
    });

    it('gets a batch', async () => {
      server.use(
        http.get('/api/v1/evals/batch/:id', () => {
          return HttpResponse.json({ data: { id: 'b-1', runs: [] } });
        }),
      );
      const result = await api.evals.getBatch('b-1');
      expect(result.data.id).toBe('b-1');
    });

    it('triggers bootstrap', async () => {
      server.use(
        http.post('/api/v1/evals/bootstrap', () => {
          return HttpResponse.json({ data: { id: 'bs-1', status: 'pending' } });
        }),
      );
      const result = await api.evals.bootstrap({ repo_id: 'r-1' });
      expect(result.data.id).toBe('bs-1');
    });

    it('gets bootstrap candidates without params', async () => {
      server.use(
        http.get('/api/v1/evals/bootstrap/candidates', () => {
          return HttpResponse.json({ data: { id: 'bs-1', candidates: [] } });
        }),
      );
      const result = await api.evals.getBootstrapCandidates();
      expect(result.data.id).toBe('bs-1');
    });

    it('gets bootstrap candidates with params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/evals/bootstrap/candidates', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: { id: 'bs-1', candidates: [] } });
        }),
      );
      await api.evals.getBootstrapCandidates({ repo_id: 'r-1', bootstrap_run_id: 'bs-1' });
      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('repo_id')).toBe('r-1');
      expect(url.searchParams.get('bootstrap_run_id')).toBe('bs-1');
    });

    it('accepts bootstrap candidates', async () => {
      server.use(
        http.post('/api/v1/evals/bootstrap/accept', () => {
          return HttpResponse.json({ data: [{ id: 'task-1' }] });
        }),
      );
      const result = await api.evals.acceptBootstrapCandidates({
        bootstrap_run_id: 'bs-1',
        candidate_indices: [0, 2],
      });
      expect(result.data).toHaveLength(1);
    });

    it('reviews a bootstrap candidate', async () => {
      let capturedBody: unknown;
      server.use(
        http.patch('/api/v1/evals/bootstrap/candidates/cand-1', async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({ data: { candidate_id: 'cand-1', status: 'needs_revision' } });
        }),
      );
      const result = await api.evals.reviewBootstrapCandidate('cand-1', {
        status: 'needs_revision',
        rejection_reason: 'Needs deterministic scoring.',
      });
      expect(capturedBody).toEqual({
        status: 'needs_revision',
        rejection_reason: 'Needs deterministic scoring.',
      });
      expect(result.data.status).toBe('needs_revision');
    });
  });

  describe('repository preview secret bundles', () => {
    it('lists preview secret bundles for a repository', async () => {
      server.use(
        http.get('/api/v1/repositories/repo-1/preview-secret-bundles', () => {
          return HttpResponse.json({
            data: [{
              id: 'bundle-1',
              repository_id: 'repo-1',
              name: 'staging',
              source_type: 'managed',
              exposure_policy: 'preview_runtime',
              outputs: [{ type: 'env', env: ['API_TOKEN'] }],
              created_by_user_id: 'user-1',
              created_at: '2026-01-01T00:00:00Z',
            }],
          });
        }),
      );

      const result = await api.repositories.previewSecretBundles.list('repo-1');

      expect(result.data[0].name).toBe('staging');
      expect(result.data[0].outputs[0].env).toEqual(['API_TOKEN']);
    });

    it('upserts preview secret bundles for a repository', async () => {
      let capturedBody: unknown;
      let capturedUrl: string | undefined;
      server.use(
        http.post('/api/v1/repositories/repo-1/preview-secret-bundles', async ({ request }) => {
          capturedUrl = request.url;
          capturedBody = await request.json();
          return HttpResponse.json({
            data: {
              id: 'bundle-1',
              repository_id: 'repo-1',
              name: 'staging-api',
              source_type: 'managed',
              exposure_policy: 'preview_runtime',
              outputs: [{ type: 'env', env: ['API_TOKEN'] }],
              created_by_user_id: 'user-1',
              created_at: '2026-01-01T00:00:00Z',
            },
          });
        }),
      );

      await api.repositories.previewSecretBundles.upsert('repo-1', {
        name: 'staging-api',
        source: { type: 'managed', values: { API_TOKEN: 'secret' } },
        outputs: [{ type: 'env', values: { API_TOKEN: 'secret:API_TOKEN' } }],
        exposure_policy: 'preview_runtime',
      });

      expect(capturedUrl).toContain('/api/v1/repositories/repo-1/preview-secret-bundles');
      expect(capturedBody).toEqual({
        name: 'staging-api',
        source: { type: 'managed', values: { API_TOKEN: 'secret' } },
        outputs: [{ type: 'env', values: { API_TOKEN: 'secret:API_TOKEN' } }],
        exposure_policy: 'preview_runtime',
      });
    });

    it('tests a preview secret bundle by ID', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.post('/api/v1/preview-secret-bundles/:bundleId/test', ({ params }) => {
          capturedUrl = `/api/v1/preview-secret-bundles/${params.bundleId as string}/test`;
          return HttpResponse.json({
            data: {
              status: 'ready',
              bundle: {
                id: 'bundle-1',
                repository_id: 'repo-1',
                name: 'staging',
                source_type: 'managed',
                exposure_policy: 'preview_runtime',
                outputs: [{ type: 'env', env: ['API_TOKEN'] }],
                created_by_user_id: 'user-1',
                created_at: '2026-01-01T00:00:00Z',
              },
            },
          });
        }),
      );

      const result = await api.repositories.previewSecretBundles.test('bundle-1');

      expect(capturedUrl).toBe('/api/v1/preview-secret-bundles/bundle-1/test');
      expect(result.data.status).toBe('ready');
      expect(result.data.bundle.name).toBe('staging');
    });

    it('reveals preview secret bundle source by ID', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.post('/api/v1/preview-secret-bundles/:bundleId/reveal', ({ params }) => {
          capturedUrl = `/api/v1/preview-secret-bundles/${params.bundleId as string}/reveal`;
          return HttpResponse.json({
            data: {
              bundle: {
                id: 'bundle-1',
                repository_id: 'repo-1',
                name: 'staging',
                source_type: 'managed',
                exposure_policy: 'preview_runtime',
                outputs: [{ type: 'file', path: 'development.conf.json', format: 'json' }],
                created_by_user_id: 'user-1',
                created_at: '2026-01-01T00:00:00Z',
              },
              source: { type: 'managed', values: { SECRET_FILE_CONTENT: '{"token":"super-secret"}' } },
              outputs: [{ type: 'file', path: 'development.conf.json', format: 'json', value: 'secret:SECRET_FILE_CONTENT' }],
            },
          });
        }),
      );

      const result = await api.repositories.previewSecretBundles.reveal('bundle-1');

      expect(capturedUrl).toBe('/api/v1/preview-secret-bundles/bundle-1/reveal');
      expect(result.data.source.values.SECRET_FILE_CONTENT).toBe('{"token":"super-secret"}');
    });

    it('patches a preview secret bundle by ID', async () => {
      let capturedBody: unknown;
      let capturedUrl: string | undefined;
      server.use(
        http.patch('/api/v1/preview-secret-bundles/:bundleId', async ({ request, params }) => {
          capturedUrl = `/api/v1/preview-secret-bundles/${params.bundleId as string}`;
          capturedBody = await request.json();
          return HttpResponse.json({
            data: {
              id: 'bundle-1',
              repository_id: 'repo-1',
              name: 'staging-renamed',
              source_type: 'managed',
              exposure_policy: 'preview_runtime',
              outputs: [{ type: 'env', env: ['NEW_TOKEN'] }],
              created_by_user_id: 'user-1',
              created_at: '2026-01-01T00:00:00Z',
            },
          });
        }),
      );

      await api.repositories.previewSecretBundles.patch('bundle-1', {
        name: 'staging-renamed',
        source: { type: 'managed', values: { NEW_TOKEN: 'secret' } },
        outputs: [{ type: 'env', values: { NEW_TOKEN: 'secret:NEW_TOKEN' } }],
      });

      expect(capturedUrl).toBe('/api/v1/preview-secret-bundles/bundle-1');
      expect(capturedBody).toEqual({
        name: 'staging-renamed',
        source: { type: 'managed', values: { NEW_TOKEN: 'secret' } },
        outputs: [{ type: 'env', values: { NEW_TOKEN: 'secret:NEW_TOKEN' } }],
      });
    });

    it('deletes preview secret bundles for a repository', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.delete('/api/v1/repositories/repo-1/preview-secret-bundles/:name', ({ request }) => {
          capturedUrl = request.url;
          return new HttpResponse(null, { status: 204 });
        }),
      );

      await expect(api.repositories.previewSecretBundles.delete('repo-1', 'staging')).resolves.toBeUndefined();
      expect(capturedUrl).toContain('/api/v1/repositories/repo-1/preview-secret-bundles/staging');
    });
  });

  describe('sessions.getThreadTranscriptWindow', () => {
    it('fetches latest window with no extra params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'latest', has_older: false, has_newer: false, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', { position: 'latest' });

      const url = new URL(capturedUrl!);
      expect(url.pathname).toBe('/api/v1/sessions/sess-1/threads/thread-1/transcript');
      expect(url.searchParams.get('position')).toBe('latest');
      expect(url.searchParams.get('before')).toBeNull();
      expect(url.searchParams.get('after')).toBeNull();
    });

    it('sends before cursor for older page', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'older', has_older: false, has_newer: true, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', { before: 'cursor-abc' });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('before')).toBe('cursor-abc');
      expect(url.searchParams.get('after')).toBeNull();
    });

    it('sends after cursor for newer page', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'newer', has_older: true, has_newer: false, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', { after: 'cursor-xyz' });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('after')).toBe('cursor-xyz');
      expect(url.searchParams.get('before')).toBeNull();
    });

    it('sends all anchor params for around position', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'around', has_older: true, has_newer: true, anchor_found: true, anchor_entry_id: 'msg_42', thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', {
        position: 'around',
        anchorEntryId: 'msg_42',
        anchorMessageId: 42,
        anchorTurnNumber: 3,
      });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('position')).toBe('around');
      expect(url.searchParams.get('anchor_entry_id')).toBe('msg_42');
      expect(url.searchParams.get('anchor_message_id')).toBe('42');
      expect(url.searchParams.get('anchor_turn_number')).toBe('3');
    });

    it('sends limit_turns when specified', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'latest', has_older: false, has_newer: false, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', { limitTurns: 5 });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('limit_turns')).toBe('5');
    });

    it('sends include filters when specified', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'latest', has_older: false, has_newer: false, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', { include: ['messages', 'tools'] });

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('include')).toBe('messages,tools');
    });

    it('omits null/undefined optional params', async () => {
      let capturedUrl: string | undefined;
      server.use(
        http.get('/api/v1/sessions/:id/threads/:tid/transcript', ({ request }) => {
          capturedUrl = request.url;
          return HttpResponse.json({ data: [], meta: { position: 'latest', has_older: false, has_newer: false, anchor_found: false, thread_status: 'idle' } });
        }),
      );

      await api.sessions.getThreadTranscriptWindow('sess-1', 'thread-1', {});

      const url = new URL(capturedUrl!);
      expect(url.searchParams.get('anchor_entry_id')).toBeNull();
      expect(url.searchParams.get('anchor_message_id')).toBeNull();
      expect(url.searchParams.get('anchor_turn_number')).toBeNull();
      expect(url.searchParams.get('limit_turns')).toBeNull();
    });
  });
});
