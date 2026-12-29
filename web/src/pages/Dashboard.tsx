import { useState } from 'react';
import {
  Alert,
  Anchor,
  Badge,
  Button,
  Code,
  CopyButton,
  Divider,
  Grid,
  Group,
  Modal,
  Paper,
  Select,
  Stack,
  Text,
  TextInput,
  Title,
  Tooltip,
} from '@mantine/core';
import { useDisclosure } from '@mantine/hooks';
import { notifications } from '@mantine/notifications';
import {
  IconAlertTriangle,
  IconCheck,
  IconCopy,
  IconExternalLink,
  IconLogin,
  IconLogout,
  IconPlayerPlay,
  IconRefresh,
  IconX,
} from '@tabler/icons-react';
import { api } from '../api';
import { formatDuration, formatUnix } from '../format';
import type { LogoutResult, Status } from '../types';

interface DashboardProps {
  status: Status;
  reload: () => void;
}

function CopyIconButton({ value, label }: { value: string; label?: string }) {
  return (
    <CopyButton value={value} timeout={1500}>
      {({ copied, copy }) => (
        <Tooltip label={copied ? '已复制' : label || '复制'}>
          <Button
            size="xs"
            variant="light"
            leftSection={copied ? <IconCheck size={14} /> : <IconCopy size={14} />}
            onClick={copy}
          >
            {copied ? '已复制' : '复制'}
          </Button>
        </Tooltip>
      )}
    </CopyButton>
  );
}

export default function Dashboard({ status, reload }: DashboardProps) {
  const [busy, setBusy] = useState<string | null>(null);
  const [callbackUrl, setCallbackUrl] = useState('');
  const [testModel, setTestModel] = useState<string>(status.models[0] || '');
  const [testResult, setTestResult] = useState<string | null>(null);
  const [testError, setTestError] = useState<string | null>(null);
  const [logoutOpened, logoutModal] = useDisclosure(false);
  const [logoutResult, setLogoutResult] = useState<LogoutResult | null>(null);

  const effectiveTestModel = status.models.includes(testModel)
    ? testModel
    : status.models[0] || '';

  const attempt = status.attempt;
  const attemptActive = !!attempt && (attempt.status === 'pending' || attempt.status === 'exchanging');
  const lastAttemptError = !attemptActive && attempt?.error ? attempt.error : null;

  const run = async (name: string, fn: () => Promise<void>) => {
    setBusy(name);
    try {
      await fn();
    } catch (err) {
      notifications.show({
        title: '操作失败',
        message: err instanceof Error ? err.message : String(err),
        color: 'red',
      });
    } finally {
      setBusy(null);
    }
  };

  const handleStartLogin = () =>
    run('start', async () => {
      const started = await api.loginStart();
      notifications.show({
        title: '已开始 Google 登录',
        message: started.loopback_listening
          ? '授权链接已生成，完成浏览器登录后会自动回调。'
          : '授权链接已生成；回环回调不可用，请手动粘贴回调 URL。',
        color: 'blue',
      });
      reload();
    });

  const handleCancelLogin = () =>
    run('cancel', async () => {
      await api.loginCancel();
      notifications.show({ message: '已取消当前登录尝试', color: 'gray' });
      reload();
    });

  const handleSubmitCallback = () => {
    if (!callbackUrl.trim()) {
      notifications.show({ title: '请粘贴回调 URL', message: '回调地址不能为空。', color: 'yellow' });
      return;
    }
    return run('callback', async () => {
      await api.loginCallback(callbackUrl.trim());
      setCallbackUrl('');
      notifications.show({ title: 'Google 登录完成', message: '账号凭证已保存。', color: 'teal' });
      reload();
    });
  };

  const handleRefresh = () =>
    run('refresh', async () => {
      await api.refresh();
      notifications.show({ title: 'Token 已刷新', message: '已通过 DPoP 刷新访问令牌。', color: 'teal' });
      reload();
    });

  const handleTestInference = async () => {
    setBusy('test');
    setTestResult(null);
    setTestError(null);
    try {
      const res = await api.testInference(effectiveTestModel);
      setTestResult(res.preview || '(模型返回空文本)');
      notifications.show({ title: '推理测试成功', message: `模型 ${res.model} 响应正常。`, color: 'teal' });
      reload();
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setTestError(message);
      notifications.show({ title: '推理测试失败', message, color: 'red' });
    } finally {
      setBusy(null);
    }
  };

  const handleLogout = () =>
    run('logout', async () => {
      const res = await api.logout();
      setLogoutResult(res.result);
      logoutModal.close();
      notifications.show({
        title: res.result.revoked_remotely ? '已退出登录' : '本地凭证已删除',
        message: res.result.detail,
        color: res.result.revoked_remotely ? 'teal' : 'yellow',
      });
      reload();
    });

  const baseUrl = `${window.location.origin}/v1`;
  const apiKeyHint = status.api_key_configured
    ? "Authorization: Bearer <你的 API 访问密钥>"
    : '当前未启用访问密钥，可匿名调用';
  const sampleModel = status.models[0] || 'gemini-4-hydrogen';
  const curlSample = `curl ${baseUrl}/chat/completions \\
  -H "Content-Type: application/json"${
    status.api_key_configured ? ' \\\n  -H "Authorization: Bearer $GOOGLE_OAUTH_PROXY_API_KEY"' : ''
  } \\
  -d '{
    "model": "${sampleModel}",
    "messages": [{"role": "user", "content": "Hello"}],
    "stream": true
  }'`;

  return (
    <Stack gap="md">
      <Group gap="xs">
        <Badge color={status.configured ? 'teal' : 'gray'} variant="light">
          {status.configured ? 'OAuth 客户端已配置' : 'OAuth 客户端未配置'}
        </Badge>
        <Badge color={status.authenticated ? 'teal' : 'gray'} variant="light">
          {status.authenticated ? '已登录' : '未登录'}
        </Badge>
        <Badge color={status.plan_scope_granted ? 'teal' : 'yellow'} variant="light">
          {status.plan_scope_granted ? 'peruserquota 已授权' : 'peruserquota 未授权'}
        </Badge>
        <Badge color={status.inference_tested ? 'teal' : 'gray'} variant="light">
          {status.inference_tested ? '推理已测试' : '推理未测试'}
        </Badge>
        {status.account?.dpop_bound && (
          <Badge color="blue" variant="light">
            DPoP 已绑定
          </Badge>
        )}
      </Group>

      {!status.configured && (
        <Alert color="yellow" title="需要配置 Google OAuth 客户端" icon={<IconAlertTriangle size={18} />}>
          请到「配置」页填写 Google OAuth Desktop App 的 Client ID 和 Client Secret，或设置环境变量{' '}
          <span className="mono">GOOGLE_OAUTH_CLIENT_ID</span> / <span className="mono">GOOGLE_OAUTH_CLIENT_SECRET</span>。
        </Alert>
      )}

      {status.client_id_mismatch && (
        <Alert color="orange" title="凭证与当前 Client ID 不匹配" icon={<IconAlertTriangle size={18} />}>
          已保存的 OAuth 凭证绑定的是另一个 Client ID，请重新开始 Google 登录。
        </Alert>
      )}

      {logoutResult && (
        <Alert color={logoutResult.revoked_remotely ? 'teal' : 'yellow'} title="退出登录结果">
          {logoutResult.detail}
        </Alert>
      )}

      <Grid gap="md">
        <Grid.Col span={{ base: 12, md: 6 }}>
          <Paper withBorder radius="md" p="lg" h="100%">
            <Title order={5} mb="sm">
              账号信息
            </Title>
            {status.account ? (
              <Stack gap="xs">
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    邮箱
                  </Text>
                  <Text size="sm" fw={500} className="wrap-anywhere">
                    {status.account.email || '—'}
                  </Text>
                </Group>
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    账户 ID
                  </Text>
                  <Code className="wrap-anywhere">{status.account.sub}</Code>
                </Group>
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    访问令牌过期
                  </Text>
                  <Text size="sm" fw={500}>
                    {formatDuration(status.account.expires_in)}
                  </Text>
                </Group>
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    过期时间点
                  </Text>
                  <Text size="sm">{formatUnix(status.account.expires_at)}</Text>
                </Group>
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    DPoP 设备密钥
                  </Text>
                  <Text size="sm">{status.account.dpop_bound ? '已绑定（P-256）' : '未绑定'}</Text>
                </Group>
                <Group justify="space-between" wrap="nowrap">
                  <Text size="sm" c="dimmed">
                    DPoP Nonce
                  </Text>
                  <Text size="sm">{status.account.has_dpop_nonce ? '已缓存' : '下一次刷新时获取'}</Text>
                </Group>
                <div>
                  <Text size="sm" c="dimmed" mb={4}>
                    Scope
                  </Text>
                  <Code block className="wrap-anywhere">
                    {status.account.scope || status.scope}
                  </Code>
                </div>
                {status.last_inference_tested_at && (
                  <Text size="xs" c="dimmed">
                    最近推理测试：{formatUnix(status.last_inference_tested_at)}
                  </Text>
                )}
              </Stack>
            ) : (
              <Text size="sm" c="dimmed">
                尚未连接 Google 账号。点击右侧「开始 Google 登录」生成授权链接。
              </Text>
            )}
          </Paper>
        </Grid.Col>

        <Grid.Col span={{ base: 12, md: 6 }}>
          <Paper withBorder radius="md" p="lg" h="100%">
            <Title order={5} mb="sm">
              Google 登录
            </Title>
            {attemptActive && attempt ? (
              <Stack gap="sm">
                <Alert color="blue" title={attempt.status === 'exchanging' ? '正在交换授权码…' : '等待 Google 登录'}>
                  {attempt.status === 'pending'
                    ? `请在 ${formatDuration(attempt.expires_in)} 内完成浏览器授权。`
                    : '已收到回调，正在与 Google 交换 Token。'}
                </Alert>
                {attempt.authorize_url && (
                  <>
                    <Text size="sm" fw={500}>
                      1. 打开授权链接完成登录
                    </Text>
                    <Code block className="wrap-anywhere">
                      {attempt.authorize_url}
                    </Code>
                    <Group gap="xs">
                      <CopyIconButton value={attempt.authorize_url} label="复制授权链接" />
                      <Button
                        size="xs"
                        component="a"
                        href={attempt.authorize_url}
                        target="_blank"
                        rel="noreferrer"
                        leftSection={<IconExternalLink size={14} />}
                      >
                        打开授权页面
                      </Button>
                    </Group>
                    <Text size="sm" fw={500} mt={4}>
                      2. 回调地址
                    </Text>
                    <Code block className="wrap-anywhere">
                      {attempt.redirect_uri}
                    </Code>
                    <Badge color={attempt.loopback_listening ? 'teal' : 'yellow'} variant="light">
                      {attempt.loopback_listening
                        ? '本地回环回调监听中，本地部署会自动完成'
                        : '回环监听不可用，请使用下方手动粘贴'}
                    </Badge>
                    <Text size="sm" fw={500} mt={4}>
                      3. 远程 / 无法自动回调时手动粘贴
                    </Text>
                    <Text size="xs" c="dimmed">
                      在浏览器完成授权后，复制地址栏里完整的 <span className="mono">http://127.0.0.1:.../oauth2callback?...</span>{' '}
                      URL，粘贴到下面并提交。
                    </Text>
                    <TextInput
                      placeholder="http://127.0.0.1:8787/oauth2callback?state=...&code=..."
                      value={callbackUrl}
                      onChange={(event) => setCallbackUrl(event.currentTarget.value)}
                      onKeyDown={(event) => {
                        if (event.key === 'Enter') handleSubmitCallback();
                      }}
                    />
                    <Group gap="xs">
                      <Button
                        size="xs"
                        loading={busy === 'callback'}
                        onClick={handleSubmitCallback}
                        leftSection={<IconCheck size={14} />}
                      >
                        提交回调 URL
                      </Button>
                      <Button
                        size="xs"
                        variant="light"
                        color="red"
                        loading={busy === 'cancel'}
                        onClick={handleCancelLogin}
                        leftSection={<IconX size={14} />}
                      >
                        取消登录
                      </Button>
                    </Group>
                  </>
                )}
                {!attempt.authorize_url && (
                  <Button
                    size="xs"
                    variant="light"
                    color="red"
                    loading={busy === 'cancel'}
                    onClick={handleCancelLogin}
                    leftSection={<IconX size={14} />}
                  >
                    取消登录
                  </Button>
                )}
              </Stack>
            ) : (
              <Stack gap="sm">
                {lastAttemptError && (
                  <Alert color="red" title="上一次登录未完成">
                    {lastAttemptError}
                  </Alert>
                )}
                <Text size="sm" c="dimmed">
                  生成 Google OAuth 授权链接（PKCE S256 + OIDC，每次登录生成新的 P-256 DPoP 设备密钥）。
                </Text>
                <Group>
                  <Button
                    loading={busy === 'start'}
                    disabled={!status.configured}
                    onClick={handleStartLogin}
                    leftSection={<IconLogin size={16} />}
                  >
                    开始 Google 登录
                  </Button>
                </Group>
              </Stack>
            )}
          </Paper>
        </Grid.Col>
      </Grid>

      <Grid gap="md">
        <Grid.Col span={{ base: 12, md: 6 }}>
          <Paper withBorder radius="md" p="lg" h="100%">
            <Title order={5} mb="sm">
              Token 与推理
            </Title>
            <Stack gap="sm">
              <Group>
                <Button
                  variant="light"
                  loading={busy === 'refresh'}
                  disabled={!status.authenticated}
                  onClick={handleRefresh}
                  leftSection={<IconRefresh size={16} />}
                >
                  手动刷新 Token (DPoP)
                </Button>
                <Button
                  variant="light"
                  color="red"
                  disabled={!status.has_stored_credential}
                  onClick={logoutModal.open}
                  leftSection={<IconLogout size={16} />}
                >
                  退出登录
                </Button>
              </Group>
              <Divider label="测试推理" labelPosition="left" />
              <Group align="flex-end" gap="xs">
                <Select
                  label="测试模型"
                  data={status.models}
                  value={effectiveTestModel}
                  onChange={(value) => setTestModel(value || '')}
                  allowDeselect={false}
                  style={{ flex: 1 }}
                />
                <Button
                  loading={busy === 'test'}
                  disabled={!status.authenticated}
                  onClick={handleTestInference}
                  leftSection={<IconPlayerPlay size={16} />}
                >
                  测试推理
                </Button>
              </Group>
              {testError && (
                <Alert color="red" title="测试推理失败">
                  <span className="wrap-anywhere">{testError}</span>
                </Alert>
              )}
              {testResult && (
                <Alert color="teal" title="模型返回">
                  <Code block className="wrap-anywhere">
                    {testResult}
                  </Code>
                </Alert>
              )}
              <Text size="xs" c="dimmed">
                测试会向 <span className="mono">{status.api_base}/interactions:createPerUserQuota</span> 发送 "Reply with OK."。
              </Text>
            </Stack>
          </Paper>
        </Grid.Col>

        <Grid.Col span={{ base: 12, md: 6 }}>
          <Paper withBorder radius="md" p="lg" h="100%">
            <Title order={5} mb="sm">
              OpenAI 兼容接口
            </Title>
            <Stack gap="xs">
              <Group justify="space-between" wrap="nowrap">
                <Text size="sm" c="dimmed">
                  Base URL
                </Text>
                <Group gap="xs" wrap="nowrap">
                  <Code>{baseUrl}</Code>
                  <CopyIconButton value={baseUrl} />
                </Group>
              </Group>
              <Group justify="space-between">
                <Text size="sm" c="dimmed">
                  端点
                </Text>
                <Text size="sm" className="mono">
                  /v1/chat/completions · /v1/models
                </Text>
              </Group>
              <Group justify="space-between">
                <Text size="sm" c="dimmed">
                  鉴权
                </Text>
                <Text size="sm">{apiKeyHint}</Text>
              </Group>
              <Group justify="space-between">
                <Text size="sm" c="dimmed">
                  默认模型
                </Text>
                <Text size="sm" className="mono">
                  {sampleModel}
                </Text>
              </Group>
              <div>
                <Group justify="space-between" mb={4}>
                  <Text size="sm" c="dimmed">
                    快速调用
                  </Text>
                  <CopyIconButton value={curlSample} label="复制 curl 示例" />
                </Group>
                <Code block className="wrap-anywhere">
                  {curlSample}
                </Code>
              </div>
              <Anchor size="xs" href="/api/status" target="_blank" rel="noreferrer">
                查看 /api/status（需要密钥时可能返回 401）
              </Anchor>
            </Stack>
          </Paper>
        </Grid.Col>
      </Grid>

      <Modal opened={logoutOpened} onClose={logoutModal.close} title="退出登录">
        <Stack>
          <Text size="sm">
            将删除本地保存的凭证文件，并尝试向 Google 撤销 refresh token。确定要断开连接吗？
          </Text>
          <Group justify="flex-end">
            <Button variant="default" onClick={logoutModal.close}>
              取消
            </Button>
            <Button color="red" loading={busy === 'logout'} onClick={handleLogout}>
              确认退出
            </Button>
          </Group>
        </Stack>
      </Modal>
    </Stack>
  );
}
