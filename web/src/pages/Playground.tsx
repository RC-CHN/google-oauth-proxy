import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Badge,
  Button,
  Code,
  Group,
  Paper,
  Select,
  Stack,
  Switch,
  Text,
  Textarea,
  Title,
} from '@mantine/core';
import { notifications } from '@mantine/notifications';
import { IconClearAll, IconSend } from '@tabler/icons-react';
import { authHeaders, getApiKey } from '../api';
import type { Status } from '../types';

interface PlaygroundProps {
  status: Status;
}

interface Turn {
  role: 'user' | 'assistant';
  content: string;
  reasoning?: string;
  toolCalls?: { name: string; arguments: string }[];
  signature?: string;
  finishReason?: string;
  usage?: unknown;
  error?: string;
}

interface StreamChunk {
  choices?: { delta?: Record<string, any>; finish_reason?: string | null }[];
  usage?: unknown;
  error?: { message?: string };
}

export default function Playground({ status }: PlaygroundProps) {
  const [model, setModel] = useState(status.models[0] || '');
  const [prompt, setPrompt] = useState('你好，请用一句话介绍一下你自己。');
  const [stream, setStream] = useState(true);
  const [turns, setTurns] = useState<Turn[]>([]);
  const [sending, setSending] = useState(false);
  const bottomRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (status.models.length > 0 && !status.models.includes(model)) {
      setModel(status.models[0]);
    }
  }, [status.models, model]);

  useEffect(() => {
    bottomRef.current?.scrollIntoView({ behavior: 'smooth', block: 'end' });
  }, [turns]);

  const updateAssistant = (updater: (turn: Turn) => Turn) => {
    setTurns((prev) => {
      const next = [...prev];
      for (let i = next.length - 1; i >= 0; i -= 1) {
        if (next[i].role === 'assistant') {
          next[i] = updater(next[i]);
          break;
        }
      }
      return next;
    });
  };

  const handleSend = async () => {
    const text = prompt.trim();
    if (!text || sending) return;
    const historyMessages: { role: string; content: string }[] = [];
    for (const turn of turns) {
      if (turn.role === 'user') historyMessages.push({ role: 'user', content: turn.content });
      else if (turn.role === 'assistant' && !turn.error && turn.content) {
        historyMessages.push({ role: 'assistant', content: turn.content });
      }
    }
    historyMessages.push({ role: 'user', content: text });
    setTurns((prev) => [...prev, { role: 'user', content: text }, { role: 'assistant', content: '' }]);
    setPrompt('');
    setSending(true);
    try {
      const body: Record<string, unknown> = {
        model,
        messages: historyMessages,
        stream,
      };
      if (stream) {
        body.stream_options = { include_usage: true };
      }
      const res = await fetch('/v1/chat/completions', {
        method: 'POST',
        headers: authHeaders({ 'Content-Type': 'application/json' }),
        body: JSON.stringify(body),
      });
      if (!res.ok) {
        let message = `请求失败 (HTTP ${res.status})`;
        try {
          const data = await res.json();
          if (data?.error?.message) message = data.error.message;
        } catch {
          // ignore parse error
        }
        if (res.status === 401) {
          message = `${message}（请在右上角「API 访问密钥」里填写访问密钥）`;
        }
        updateAssistant((turn) => ({ ...turn, error: message }));
        return;
      }
      if (!stream) {
        const data = await res.json();
        const message = data?.choices?.[0]?.message || {};
        const toolCalls = Array.isArray(message.tool_calls)
          ? message.tool_calls.map((tc: any) => ({
              name: tc?.function?.name || '',
              arguments: tc?.function?.arguments || '',
            }))
          : undefined;
        updateAssistant((turn) => ({
          ...turn,
          content: message.content || '',
          reasoning: message.reasoning_content || undefined,
          signature: message.reasoning_signature || undefined,
          toolCalls,
          finishReason: data?.choices?.[0]?.finish_reason,
          usage: data?.usage,
        }));
        return;
      }
      const reader = res.body?.getReader();
      if (!reader) {
        updateAssistant((turn) => ({ ...turn, error: '浏览器无法读取流式响应。' }));
        return;
      }
      const decoder = new TextDecoder();
      let buffer = '';
      let content = '';
      let reasoning = '';
      const toolCalls: { name: string; arguments: string }[] = [];
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        let boundary = buffer.indexOf('\n\n');
        while (boundary >= 0) {
          const frame = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          boundary = buffer.indexOf('\n\n');
          const dataLines = frame
            .split('\n')
            .filter((line) => line.startsWith('data:'))
            .map((line) => line.slice(5).trimStart());
          const dataStr = dataLines.join('\n').trim();
          if (!dataStr || dataStr === '[DONE]') continue;
          let chunk: StreamChunk;
          try {
            chunk = JSON.parse(dataStr);
          } catch {
            continue;
          }
          if (chunk.error?.message) {
            updateAssistant((turn) => ({ ...turn, error: chunk.error?.message }));
            continue;
          }
          if (chunk.usage) {
            const usage = chunk.usage;
            updateAssistant((turn) => ({ ...turn, usage }));
          }
          const choice = chunk.choices?.[0];
          if (!choice) continue;
          const delta = choice.delta || {};
          if (typeof delta.content === 'string') {
            content += delta.content;
          }
          if (typeof delta.reasoning_content === 'string') {
            reasoning += delta.reasoning_content;
          }
          if (Array.isArray(delta.tool_calls)) {
            for (const tc of delta.tool_calls) {
              if (tc?.function?.name) {
                toolCalls.push({ name: tc.function.name, arguments: tc.function.arguments || '' });
              }
            }
          }
          const signature = typeof delta.reasoning_signature === 'string' ? delta.reasoning_signature : undefined;
          const finishReason = choice.finish_reason || undefined;
          updateAssistant((turn) => ({
            ...turn,
            content,
            reasoning: reasoning || undefined,
            signature: signature || turn.signature,
            toolCalls: toolCalls.length ? [...toolCalls] : turn.toolCalls,
            finishReason: finishReason || turn.finishReason,
          }));
        }
      }
    } catch (err) {
      updateAssistant((turn) => ({ ...turn, error: err instanceof Error ? err.message : String(err) }));
      notifications.show({ title: '请求失败', message: err instanceof Error ? err.message : String(err), color: 'red' });
    } finally {
      setSending(false);
    }
  };

  return (
    <Stack gap="md">
      <Paper withBorder radius="md" p="lg">
        <Group justify="space-between" mb="sm">
          <Title order={5}>对话调试</Title>
          <Badge color={getApiKey() ? 'blue' : 'gray'} variant="light">
            {getApiKey() ? '携带本地 API 密钥' : status.api_key_configured ? '缺少 API 密钥' : '匿名请求'}
          </Badge>
        </Group>
        <Stack gap="sm">
          <Group align="flex-end" gap="sm">
            <Select
              label="模型"
              data={status.models}
              value={model}
              onChange={(value) => setModel(value || '')}
              allowDeselect={false}
              style={{ flex: 1, minWidth: 220 }}
            />
            <Switch label="流式输出" checked={stream} onChange={(event) => setStream(event.currentTarget.checked)} mb={6} />
          </Group>
          <Textarea
            label="用户消息"
            value={prompt}
            onChange={(event) => setPrompt(event.currentTarget.value)}
            autosize
            minRows={2}
            placeholder="输入要发送给模型的内容…"
          />
          <Group justify="space-between">
            <Button
              variant="default"
              leftSection={<IconClearAll size={16} />}
              onClick={() => setTurns([])}
              disabled={sending || turns.length === 0}
            >
              清空对话
            </Button>
            <Button loading={sending} onClick={handleSend} leftSection={<IconSend size={16} />}>
              发送
            </Button>
          </Group>
          <Text size="xs" c="dimmed">
            请求直接发往 <span className="mono">/v1/chat/completions</span>（stream: {String(stream)}），不会自动保存对话。
          </Text>
        </Stack>
      </Paper>

      {turns.length > 0 && (
        <Stack gap="sm">
          {turns.map((turn, index) => (
            <Paper key={index} withBorder radius="md" p="md">
              <Group justify="space-between" mb={6}>
                <Badge color={turn.role === 'user' ? 'gray' : 'blue'} variant="light">
                  {turn.role === 'user' ? '用户' : '助手'}
                </Badge>
                {turn.role === 'assistant' && turn.finishReason && (
                  <Text size="xs" c="dimmed">
                    finish_reason: {turn.finishReason}
                  </Text>
                )}
              </Group>
              {turn.role === 'assistant' && turn.reasoning && (
                <div className="reasoning-block" style={{ marginBottom: 8 }}>
                  {turn.reasoning}
                </div>
              )}
              {turn.content ? <div className="turn-content">{turn.content}</div> : null}
              {turn.role === 'assistant' && !turn.content && !turn.error && sending && index === turns.length - 1 && (
                <Text size="sm" c="dimmed">
                  模型正在生成…
                </Text>
              )}
              {turn.toolCalls && turn.toolCalls.length > 0 && (
                <Stack gap={4} mt="sm">
                  <Text size="xs" c="dimmed">
                    工具调用
                  </Text>
                  {turn.toolCalls.map((tc, i) => (
                    <Code block key={i} className="wrap-anywhere">
                      {tc.name}({tc.arguments})
                    </Code>
                  ))}
                </Stack>
              )}
              {turn.role === 'assistant' && turn.signature && (
                <Text size="xs" c="dimmed" mt="xs" className="wrap-anywhere">
                  reasoning_signature: {turn.signature.slice(0, 48)}
                  {turn.signature.length > 48 ? '…' : ''}
                </Text>
              )}
              {turn.usage ? (
                <Text size="xs" c="dimmed" mt="xs">
                  usage: {JSON.stringify(turn.usage)}
                </Text>
              ) : null}
              {turn.error && (
                <Alert color="red" mt="sm" title="错误">
                  <span className="wrap-anywhere">{turn.error}</span>
                </Alert>
              )}
            </Paper>
          ))}
          <div ref={bottomRef} />
        </Stack>
      )}
    </Stack>
  );
}
