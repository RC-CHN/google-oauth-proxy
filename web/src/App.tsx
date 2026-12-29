import { useCallback, useEffect, useRef, useState } from 'react';
import {
  ActionIcon,
  Alert,
  AppShell,
  Badge,
  Burger,
  Button,
  Center,
  Container,
  Group,
  Loader,
  Modal,
  NavLink,
  Paper,
  PasswordInput,
  Stack,
  Text,
  Title,
  Tooltip,
  useComputedColorScheme,
  useMantineColorScheme,
} from '@mantine/core';
import { useDisclosure } from '@mantine/hooks';
import { notifications } from '@mantine/notifications';
import { IconHome, IconKey, IconMessages, IconMoon, IconSettings, IconShieldCheck, IconSun } from '@tabler/icons-react';
import { api, ApiAuthError, getApiKey, setApiKey } from './api';
import type { Status } from './types';
import Dashboard from './pages/Dashboard';
import Settings from './pages/Settings';
import Playground from './pages/Playground';

type TabKey = 'dashboard' | 'settings' | 'playground';

export default function App() {
  const [tab, setTab] = useState<TabKey>('dashboard');
  const [status, setStatus] = useState<Status | null>(null);
  const [authRequired, setAuthRequired] = useState(false);
  const [fatalError, setFatalError] = useState<string | null>(null);
  const [tokenInput, setTokenInput] = useState(getApiKey());
  const [tokenModalOpened, { open: openTokenModal, close: closeTokenModal }] = useDisclosure(false);
  const [navOpened, { toggle: toggleNav, close: closeNav }] = useDisclosure(false);
  const { setColorScheme } = useMantineColorScheme();
  const computedColorScheme = useComputedColorScheme('light');
  const statusRef = useRef<Status | null>(null);
  const pendingRef = useRef(false);

  useEffect(() => {
    statusRef.current = status;
    pendingRef.current = !!(
      status?.attempt &&
      (status.attempt.status === 'pending' || status.attempt.status === 'exchanging')
    );
  }, [status]);

  const loadStatus = useCallback(async (): Promise<boolean> => {
    try {
      const next = await api.status();
      setStatus(next);
      setAuthRequired(false);
      setFatalError(null);
      return true;
    } catch (err) {
      if (err instanceof ApiAuthError) {
        setAuthRequired(true);
        return false;
      }
      setFatalError(err instanceof Error ? err.message : String(err));
      return true;
    }
  }, []);

  useEffect(() => {
    if (authRequired) return;
    let stopped = false;
    let handle: number | undefined;
    const loop = async () => {
      if (stopped) return;
      const shouldContinue = await loadStatus();
      if (stopped || !shouldContinue) return;
      handle = window.setTimeout(loop, pendingRef.current ? 1200 : 2500);
    };
    loop();
    return () => {
      stopped = true;
      if (handle !== undefined) window.clearTimeout(handle);
    };
  }, [authRequired, loadStatus]);

  const submitToken = () => {
    setApiKey(tokenInput);
    loadStatus();
  };

  if (authRequired && !status) {
    return (
      <Center mih="100vh" p="md">
        <Paper withBorder shadow="sm" p="xl" radius="md" w={440}>
          <Stack>
            <Title order={3}>需要 API 访问密钥</Title>
            <Text size="sm" c="dimmed">
              这个代理已启用访问密钥保护。请输入配置里的 <span className="mono">api_key</span>（或环境变量{' '}
              <span className="mono">GOOGLE_OAUTH_PROXY_API_KEY</span>）。密钥只会保存在当前浏览器。
            </Text>
            <PasswordInput
              label="API 访问密钥"
              value={tokenInput}
              onChange={(event) => setTokenInput(event.currentTarget.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter') submitToken();
              }}
            />
            <Group justify="space-between">
              <Button
                variant="subtle"
                size="xs"
                onClick={() => {
                  setTokenInput('');
                  setApiKey('');
                  loadStatus();
                }}
              >
                清除本地令牌并重试
              </Button>
              <Button onClick={submitToken}>保存并重试</Button>
            </Group>
          </Stack>
        </Paper>
      </Center>
    );
  }

  if (!status) {
    if (fatalError) {
      return (
        <Center mih="100vh" p="md">
          <Paper withBorder p="xl" radius="md" w={480}>
            <Stack>
              <Title order={4}>无法连接后端</Title>
              <Text size="sm" c="red">
                {fatalError}
              </Text>
              <Button onClick={loadStatus}>重试</Button>
            </Stack>
          </Paper>
        </Center>
      );
    }
    return (
      <Center mih="100vh">
        <Loader />
      </Center>
    );
  }

  return (
    <>
      <AppShell
        header={{ height: 60 }}
        navbar={{ width: 220, breakpoint: 'sm', collapsed: { mobile: !navOpened } }}
        padding="md"
      >
        <AppShell.Header>
          <Group h="100%" px="md" justify="space-between" wrap="nowrap">
            <Group gap="sm" wrap="nowrap">
              <Burger opened={navOpened} onClick={toggleNav} hiddenFrom="sm" size="sm" />
              <IconShieldCheck size={26} />
              <div>
                <Text fw={700} size="md" lh={1.2}>
                  Google OAuth Proxy
                </Text>
                <Text size="xs" c="dimmed">
                  Interactions per-user-quota · OpenAI 兼容 · {__APP_VERSION__}
                </Text>
              </div>
            </Group>
            <Group gap="xs" wrap="nowrap">
              <Badge color={status.authenticated ? 'teal' : 'gray'} variant="light">
                {status.authenticated ? '已登录' : '未登录'}
              </Badge>
              <Badge color={status.api_key_configured ? 'blue' : 'gray'} variant="outline" visibleFrom="sm">
                {status.api_key_configured ? 'API 密钥已启用' : '无 API 密钥'}
              </Badge>
              <Tooltip label="API 访问密钥">
                <ActionIcon
                  variant="subtle"
                  aria-label="API 访问密钥"
                  onClick={() => {
                    setTokenInput(getApiKey());
                    openTokenModal();
                  }}
                >
                  <IconKey size={18} />
                </ActionIcon>
              </Tooltip>
              <Tooltip label={computedColorScheme === 'dark' ? '切换浅色' : '切换深色'}>
                <ActionIcon
                  variant="subtle"
                  aria-label="切换主题"
                  onClick={() => setColorScheme(computedColorScheme === 'dark' ? 'light' : 'dark')}
                >
                  {computedColorScheme === 'dark' ? <IconSun size={18} /> : <IconMoon size={18} />}
                </ActionIcon>
              </Tooltip>
            </Group>
          </Group>
        </AppShell.Header>

        <AppShell.Navbar p="xs">
          <NavLink
            label="概览与登录"
            leftSection={<IconHome size={18} />}
            active={tab === 'dashboard'}
            onClick={() => {
              setTab('dashboard');
              closeNav();
            }}
          />
          <NavLink
            label="配置"
            leftSection={<IconSettings size={18} />}
            active={tab === 'settings'}
            onClick={() => {
              setTab('settings');
              closeNav();
            }}
          />
          <NavLink
            label="对话调试"
            leftSection={<IconMessages size={18} />}
            active={tab === 'playground'}
            onClick={() => {
              setTab('playground');
              closeNav();
            }}
          />
        </AppShell.Navbar>

        <AppShell.Main>
          <Container size="lg" px={0}>
            {fatalError && (
              <Alert color="red" mb="md" title="状态刷新失败">
                {fatalError}
              </Alert>
            )}
            {tab === 'dashboard' && <Dashboard status={status} reload={loadStatus} />}
            {tab === 'settings' && <Settings reload={loadStatus} />}
            {tab === 'playground' && <Playground status={status} />}
          </Container>
        </AppShell.Main>
      </AppShell>

      <Modal opened={tokenModalOpened} onClose={closeTokenModal} title="API 访问密钥">
        <Stack>
          <Text size="sm" c="dimmed">
            这里填写代理自身的访问密钥（配置里的 <span className="mono">api_key</span> 或环境变量{' '}
            <span className="mono">GOOGLE_OAUTH_PROXY_API_KEY</span>）。只保存在当前浏览器的 localStorage。
          </Text>
          <PasswordInput
            label="密钥"
            value={tokenInput}
            placeholder={status.api_key_configured ? '输入 API 访问密钥' : '当前未启用访问密钥'}
            onChange={(event) => setTokenInput(event.currentTarget.value)}
          />
          <Group justify="flex-end">
            <Button
              variant="default"
              onClick={() => {
                setTokenInput('');
                setApiKey('');
                closeTokenModal();
                notifications.show({ message: '已清除本地访问密钥', color: 'gray' });
                loadStatus();
              }}
            >
              清除
            </Button>
            <Button
              onClick={() => {
                setApiKey(tokenInput);
                closeTokenModal();
                notifications.show({ message: '已保存访问密钥', color: 'teal' });
                loadStatus();
              }}
            >
              保存
            </Button>
          </Group>
        </Stack>
      </Modal>
    </>
  );
}
