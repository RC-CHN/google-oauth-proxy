import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  Divider,
  Group,
  NumberInput,
  Paper,
  PasswordInput,
  Select,
  SimpleGrid,
  Stack,
  Text,
  Textarea,
  TextInput,
  Title,
} from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { IconDeviceFloppy, IconRefresh } from '@tabler/icons-react';
import { api, getApiKey, setApiKey } from '../api';
import type { ConfigUpdate, ConfigView } from '../types';

interface SettingsProps {
  reload: () => void;
}

const THINKING_LEVELS = [
  { value: '', label: '自动（不发送 thinking_level）' },
  { value: 'minimal', label: 'minimal' },
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'xhigh', label: 'xhigh' },
];

export default function Settings({ reload }: SettingsProps) {
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [meta, setMeta] = useState<ConfigView | null>(null);

  const [clientId, setClientId] = useState('');
  const [clientSecret, setClientSecret] = useState('');
  const [clearClientSecret, setClearClientSecret] = useState(false);
  const [scope, setScope] = useState('');
  const [headersText, setHeadersText] = useState('{}');
  const [apiBase, setApiBase] = useState('');
  const [apiRevision, setApiRevision] = useState('');
  const [loopbackPort, setLoopbackPort] = useState<number>(8787);
  const [proxy, setProxy] = useState('');
  const [timeoutSeconds, setTimeoutSeconds] = useState<number>(300);
  const [thinkingLevel, setThinkingLevel] = useState('');
  const [modelsText, setModelsText] = useState('');
  const [apiKeyInput, setApiKeyInput] = useState('');
  const [clearApiKey, setClearApiKey] = useState(false);
  const [hasLocalToken, setHasLocalToken] = useState(() => getApiKey() !== '');

  const populate = useCallback((cfg: ConfigView) => {
    setMeta(cfg);
    setClientId(cfg.client_id || '');
    setClientSecret('');
    setClearClientSecret(false);
    setScope(cfg.scope || '');
    setHeadersText(JSON.stringify(cfg.custom_headers || {}, null, 2));
    setApiBase(cfg.api_base || '');
    setApiRevision(cfg.api_revision || '');
    setLoopbackPort(cfg.loopback_port ?? 8787);
    setProxy(cfg.proxy || '');
    setTimeoutSeconds(cfg.timeout ?? 300);
    setThinkingLevel(cfg.thinking_level || '');
    setModelsText((cfg.models || []).join('\n'));
    setApiKeyInput('');
    setClearApiKey(false);
  }, []);

  const loadConfig = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const cfg = await api.getConfig();
      populate(cfg);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, [populate]);

  useEffect(() => {
    let cancelled = false;
    api
      .getConfig()
      .then((cfg) => {
        if (cancelled) return;
        populate(cfg);
        setError(null);
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        setError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [populate]);

  const handleSave = async () => {
    setError(null);
    let parsedHeaders: Record<string, string>;
    try {
      const raw = headersText.trim() ? JSON.parse(headersText) : {};
      if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) {
        throw new Error('自定义请求头必须是 JSON 对象');
      }
      parsedHeaders = {};
      for (const [key, value] of Object.entries(raw)) {
        if (typeof value !== 'string') {
          throw new Error(`请求头 "${key}" 的值必须是字符串`);
        }
        parsedHeaders[key] = value;
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setError(`自定义请求头 JSON 无效：${message}`);
      notifications.show({ title: '保存失败', message: `自定义请求头 JSON 无效：${message}`, color: 'red' });
      return;
    }

    const models = modelsText
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter((line) => line.length > 0);

    const update: ConfigUpdate = {
      client_id: clientId.trim(),
      clear_client_secret: clearClientSecret,
      scope: scope.trim(),
      custom_headers: parsedHeaders,
      api_base: apiBase.trim(),
      api_revision: apiRevision.trim(),
      loopback_port: loopbackPort ?? 0,
      proxy: proxy.trim(),
      timeout: timeoutSeconds ?? 300,
      thinking_level: thinkingLevel,
      models,
      clear_api_key: clearApiKey,
    };
    if (clientSecret.trim() !== '') {
      update.client_secret = clientSecret.trim();
    }
    if (apiKeyInput.trim() !== '') {
      update.api_key = apiKeyInput.trim();
    }

    setSaving(true);
    try {
      const saved = await api.updateConfig(update);
      if (update.api_key) {
        setApiKey(update.api_key);
        setHasLocalToken(true);
      }
      if (update.clear_api_key) {
        setApiKey('');
        setHasLocalToken(false);
      }
      populate(saved);
      notifications.show({ title: '配置已保存', message: '新的设置已立即生效。', color: 'teal' });
      reload();
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      setError(message);
      notifications.show({ title: '保存失败', message, color: 'red' });
    } finally {
      setSaving(false);
    }
  };

  if (loading && !meta) {
    return (
      <Paper withBorder radius="md" p="lg">
        <Text c="dimmed">正在加载配置…</Text>
      </Paper>
    );
  }

  return (
    <Stack gap="md">
      <Paper withBorder radius="md" p="lg">
        <Group justify="space-between" mb="md">
          <div>
            <Title order={5}>代理配置</Title>
            <Text size="xs" c="dimmed">
              保存后写入数据目录的 config.json（权限 0600），并立即更新 OAuth 与推理运行时设置。
            </Text>
          </div>
          <Button variant="light" size="xs" leftSection={<IconRefresh size={14} />} onClick={loadConfig} loading={loading}>
            重新加载
          </Button>
        </Group>

        <Stack gap="lg">
          <div>
            <Title order={6} mb="xs">
              Google OAuth 客户端
            </Title>
            <Stack gap="sm">
              <TextInput
                label="Client ID"
                value={clientId}
                onChange={(event) => setClientId(event.currentTarget.value)}
                placeholder={meta?.client_id_from_env ? '由环境变量 GOOGLE_OAUTH_CLIENT_ID 提供' : 'Google OAuth Desktop App Client ID'}
                description={
                  meta?.client_id_from_env
                    ? '当前留空时使用环境变量 GOOGLE_OAUTH_CLIENT_ID。'
                    : '填写后在 Google Cloud Console 创建 OAuth 客户端（桌面应用类型）。'
                }
                className="mono"
              />
              <PasswordInput
                label="Client Secret"
                value={clientSecret}
                onChange={(event) => setClientSecret(event.currentTarget.value)}
                placeholder={
                  meta?.client_secret_configured
                    ? meta?.client_secret_from_env
                      ? '已由环境变量提供，留空保持不变'
                      : '已配置，留空保持不变'
                    : '输入 Client Secret'
                }
                description="出于安全考虑不会回显已保存的值；留空表示保持不变。"
                disabled={clearClientSecret}
              />
              <Checkbox
                label="清除已保存的 Client Secret"
                checked={clearClientSecret}
                disabled={!meta?.client_secret_configured || meta?.client_secret_from_env}
                onChange={(event) => setClearClientSecret(event.currentTarget.checked)}
              />
              <TextInput
                label="OAuth Scope"
                value={scope}
                onChange={(event) => setScope(event.currentTarget.value)}
                description="必须同时包含 openid 与 https://www.googleapis.com/auth/generative-language.peruserquota。"
                className="mono"
              />
            </Stack>
          </div>

          <Divider />

          <div>
            <Title order={6} mb="xs">
              推理与网络
            </Title>
            <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
              <TextInput
                label="API Base URL"
                value={apiBase}
                onChange={(event) => setApiBase(event.currentTarget.value)}
                description="只允许 https://generativelanguage.googleapis.com 的 /v1beta、/v1、/v1alpha。"
                className="mono"
              />
              <TextInput
                label="Api-Revision（可选）"
                value={apiRevision}
                onChange={(event) => setApiRevision(event.currentTarget.value)}
                placeholder="留空不发送该请求头"
                className="mono"
              />
              <NumberInput
                label="流式读取超时（秒）"
                value={timeoutSeconds}
                onChange={(value) => setTimeoutSeconds(typeof value === 'number' ? value : Number(value) || 300)}
                min={1}
                max={86400}
              />
              <NumberInput
                label="Loopback 回调端口"
                value={loopbackPort}
                onChange={(value) => setLoopbackPort(typeof value === 'number' ? value : Number(value) || 0)}
                min={0}
                max={65535}
                description="0 表示随机空闲端口；8787 为默认本地回调端口。"
              />
              <TextInput
                label="HTTP 代理（可选）"
                value={proxy}
                onChange={(event) => setProxy(event.currentTarget.value)}
                placeholder="http://127.0.0.1:7890（留空继承环境代理）"
                className="mono"
              />
              <Select
                label="默认思考等级"
                value={thinkingLevel}
                onChange={(value) => setThinkingLevel(value || '')}
                data={THINKING_LEVELS}
                allowDeselect={false}
              />
            </SimpleGrid>
            <Stack gap="sm" mt="sm">
              <Textarea
                label="自定义请求头（JSON）"
                value={headersText}
                onChange={(event) => setHeadersText(event.currentTarget.value)}
                autosize
                minRows={3}
                styles={{ input: { fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace' } }}
                description="默认请求头由构建时注入的默认值提供，可在此覆盖；把某项设为空字符串可省略该默认头。Authorization 与 Content-Type 由协议强制管理，写这里会被忽略。"
              />
              <Textarea
                label="模型列表（每行一个）"
                value={modelsText}
                onChange={(event) => setModelsText(event.currentTarget.value)}
                autosize
                minRows={4}
                styles={{ input: { fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace' } }}
                description="peruserquota OAuth Token 无法调用 models.list，此列表即 /v1/models 与前端返回的静态目录；第一项为默认模型。留空则恢复内置默认列表。"
              />
            </Stack>
          </div>

          <Divider />

          <div>
            <Title order={6} mb="xs">
              代理访问控制
            </Title>
            <Stack gap="sm">
              <PasswordInput
                label="API 访问密钥（可选）"
                value={apiKeyInput}
                onChange={(event) => setApiKeyInput(event.currentTarget.value)}
                placeholder={
                  meta?.api_key_configured
                    ? meta?.api_key_from_env
                      ? '已由环境变量提供，留空保持不变'
                      : '已配置，留空保持不变'
                    : '设置后 /v1 与 /api 均需 Authorization: Bearer <密钥>'
                }
                description="留空表示保持不变。保存新密钥后会自动更新当前浏览器里的本地令牌。"
                disabled={clearApiKey}
              />
              <Checkbox
                label="清除 API 访问密钥（将允许匿名访问 /v1 与 /api）"
                checked={clearApiKey}
                disabled={!meta?.api_key_configured || meta?.api_key_from_env}
                onChange={(event) => setClearApiKey(event.currentTarget.checked)}
              />
              {hasLocalToken && (
                <Alert color="blue" variant="light">
                  当前浏览器已保存一个 API 访问密钥。如果它与后端配置不一致，接口会返回 401。
                </Alert>
              )}
            </Stack>
          </div>

          {error && (
            <Alert color="red" title="保存失败">
              <span className="wrap-anywhere">{error}</span>
            </Alert>
          )}

          <Group justify="flex-end">
            <Button
              variant="default"
              onClick={() => {
                if (meta) populate(meta);
                setError(null);
              }}
            >
              重置改动
            </Button>
            <Button loading={saving} onClick={handleSave} leftSection={<IconDeviceFloppy size={16} />}>
              保存配置
            </Button>
          </Group>
        </Stack>
      </Paper>
    </Stack>
  );
}
