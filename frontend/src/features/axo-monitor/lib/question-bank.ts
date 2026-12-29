import { nanoid } from 'nanoid';
import type { Catalog, MonitorQuestion, TaskInput } from '../data/monitor';

type QuestionFields = Pick<TaskInput, 'question' | 'answer' | 'questions'>;
type Text = (english: string, chinese: string) => string;
export const maxQuestions = 50;
export const maxQuestionTitleBytes = 200;
export const defaultCandyTitle = '糖果题';
export const uninitializedBankRevision = 'unset';

// Only a missing bank denotes a pre-bank task. An explicit [] must stay empty.
export function taskQuestions({ questions, question, answer }: QuestionFields): MonitorQuestion[] {
  return questions ?? (question || answer ? [{ id: 'legacy', question, answer, enabled: true }] : []);
}

export function cloneQuestions(questions: MonitorQuestion[]): MonitorQuestion[] {
  return questions.map(({ id, title, question, answer, enabled }) => ({
    id,
    ...(title?.trim() ? { title: title.trim() } : {}),
    question,
    answer,
    enabled,
  }));
}

export function questionsEqual(a: MonitorQuestion[], b: MonitorQuestion[]): boolean {
  if (a.length !== b.length) return false;
  return a.every((item, index) => {
    const other = b[index];
    return item.id === other.id &&
      (item.title ?? '') === (other.title ?? '') &&
      item.question === other.question &&
      item.answer === other.answer &&
      item.enabled === other.enabled;
  });
}

export function resolveSharedQuestions(
  catalog: Pick<Catalog, 'questions' | 'questions_revision' | 'default_question_title' | 'default_question' | 'default_answer' | 'default_questions'>,
  task?: QuestionFields & { questions_revision?: string },
  baseBankRevision?: string
): { questions: MonitorQuestion[]; seededFromDefaults: boolean; revision?: string } {
  const catalogRev = catalog.questions_revision;
  const taskRev = task?.questions_revision;
  // Tasks poll faster than catalog; prefer task's bank if it moved past baseBankRevision ahead of catalog.
  if (task && taskRev && baseBankRevision && taskRev !== baseBankRevision && catalogRev === baseBankRevision) {
    const taskBank = task.questions !== undefined
      ? cloneQuestions(task.questions)
      : (taskRev !== uninitializedBankRevision && !task.question.trim() && !task.answer.trim() ? [] : cloneQuestions(taskQuestions(task)));
    return { questions: taskBank, seededFromDefaults: false, revision: taskRev };
  }
  if (catalog.questions !== undefined) {
    return { questions: cloneQuestions(catalog.questions), seededFromDefaults: false, revision: catalogRev ?? taskRev };
  }
  if (task) {
    if (!task.questions && task.question.trim() && catalog.default_question.trim() && task.question.trim() === catalog.default_question.trim()) {
      const title = catalog.default_question_title?.trim() || defaultCandyTitle;
      return {
        questions: [{ id: 'legacy', ...(title ? { title } : {}), question: task.question, answer: task.answer, enabled: true }],
        seededFromDefaults: false,
        revision: taskRev ?? catalogRev,
      };
    }
    return { questions: cloneQuestions(taskQuestions(task)), seededFromDefaults: false, revision: taskRev ?? catalogRev };
  }
  const defaults = defaultQuestionBank(catalog);
  return { questions: defaults, seededFromDefaults: defaults.length > 0, revision: catalogRev };
}

export function newQuestion(): MonitorQuestion {
  return { id: nanoid(), question: '', answer: '', enabled: true };
}

export function defaultQuestionBank(
  catalog: Pick<Catalog, 'default_question_title' | 'default_question' | 'default_answer' | 'default_questions'>
): MonitorQuestion[] {
  if (catalog.default_questions && catalog.default_questions.length > 0) {
    return catalog.default_questions.map(({ id, title, question, answer, enabled }) => ({
      id, ...(title?.trim() ? { title: title.trim() } : {}), question, answer, enabled,
    }));
  }
  const question = catalog.default_question.trim();
  const answer = catalog.default_answer.trim();
  if (!question || !answer) return [];
  const title = catalog.default_question_title?.trim() || defaultCandyTitle;
  return [{ id: 'legacy', ...(title ? { title } : {}), question: catalog.default_question, answer: catalog.default_answer, enabled: true }];
}

export function questionDisplayTitle(
  item: Pick<MonitorQuestion, 'title' | 'question'>,
  catalog: Pick<Catalog, 'default_question_title' | 'default_question'> | undefined,
  text: Text
): string {
  const explicit = item.title?.trim();
  if (explicit) return explicit;
  const trimmed = item.question.trim();
  if (catalog?.default_question && trimmed === catalog.default_question.trim()) {
    return catalog.default_question_title?.trim() || defaultCandyTitle;
  }
  return trimmed.slice(0, 100) || text('Untitled question', '新题目');
}

export function questionFields(questions: MonitorQuestion[]): Required<QuestionFields> {
  const first = questions.find((item) => item.enabled);
  return { questions, question: first?.question ?? '', answer: first?.answer ?? '' };
}

export type QuestionIssue = { message: string; index?: number; field?: 'title' | 'question' | 'answer' };

export function prepareQuestions(input: QuestionFields & Pick<TaskInput, 'mode'>, text: Text):
  { fields: QuestionFields } | { issue: QuestionIssue } {
  const bank = taskQuestions(input);
  if (bank.length > maxQuestions) return { issue: { message: text('Keep at most 50 questions.', '最多保留 50 道题。') } };
  // Old basic tasks could save just one scalar. An unrelated edit must not erase it
  // or make it runnable. Editing the bank opts into complete question/answer pairs.
  const legacyOnly = input.questions == null && input.mode === 'basic' && (!input.question.trim() || !input.answer.trim());
  const encoder = new TextEncoder();
  const questions: MonitorQuestion[] = [];
  for (const [index, item] of bank.entries()) {
    const n = index + 1;
    const title = (item.title ?? '').trim();
    const question = item.question.trim();
    const answer = item.answer.trim();
    if (encoder.encode(title).length > maxQuestionTitleBytes) {
      return { issue: { index, field: 'title', message: text(`Title ${n} exceeds 200 UTF-8 bytes.`, `第 ${n} 题的标题超过 200 个 UTF-8 字节。`) } };
    }
    if (!legacyOnly && (!question || !answer)) {
      return { issue: { index, field: !question ? 'question' : 'answer', message: text(`Question ${n} needs both a question and an answer.`, `请补全第 ${n} 题的问题和答案。`) } };
    }
    if (encoder.encode(question).length > 16000) {
      return { issue: { index, field: 'question', message: text(`Question ${n} exceeds 16,000 UTF-8 bytes.`, `第 ${n} 题的问题超过 16,000 个 UTF-8 字节。`) } };
    }
    if (encoder.encode(answer).length > 2000) {
      return { issue: { index, field: 'answer', message: text(`Answer ${n} exceeds 2,000 UTF-8 bytes.`, `第 ${n} 题的答案超过 2,000 个 UTF-8 字节。`) } };
    }
    if (legacyOnly) return { fields: { question, answer } };
    questions.push({ id: item.id, ...(title ? { title } : {}), question, answer, enabled: item.enabled });
  }
  const fields = questionFields(questions);
  if (input.mode === 'iq' && !fields.question) {
    return { issue: { message: text('Enable at least one question for Answer check.', '答题校验至少需要启用一道题。') } };
  }
  return { fields };
}

export function prepareSharedTaskSubmission(
  params: {
    input: TaskInput;
    name: string;
    intervalMinutes: number;
    isEdit: boolean;
    draftQuestions: MonitorQuestion[];
    bankDirty: boolean;
    seededFromDefaults: boolean;
    baseBankRevision?: string;
    otherIQTaskNames?: string[];
  },
  text: Text
): { payload: TaskInput } | { issue: QuestionIssue } {
  const {
    input, name, intervalMinutes, isEdit, draftQuestions,
    bankDirty, seededFromDefaults, baseBankRevision, otherIQTaskNames = [],
  } = params;
  const shouldWriteBank = bankDirty || seededFromDefaults;
  if (!shouldWriteBank) {
    const enabledCount = draftQuestions.filter((item) => item.enabled && item.question.trim() && item.answer.trim()).length;
    if (input.mode === 'iq' && enabledCount === 0) {
      return { issue: { message: text('Enable at least one question for Answer check.', '答题校验至少需要启用一道题。') } };
    }
    const legacyPartialScalar = isEdit && input.questions == null && input.mode === 'basic' &&
      Boolean(input.question.trim() || input.answer.trim()) && (!input.question.trim() || !input.answer.trim());
    const payload: TaskInput = {
      name,
      targets: input.targets.map(({ channel_id, model, credential_id }) => ({ channel_id, model, credential_id })),
      interval_minutes: intervalMinutes,
      enabled: isEdit ? input.enabled : false,
      mode: input.mode,
      weekdays: input.weekdays,
      start_hour: input.start_hour,
      end_hour: input.end_hour,
      question: legacyPartialScalar ? input.question.trim() : '',
      answer: legacyPartialScalar ? input.answer.trim() : '',
    };
    return { payload };
  }
  const bank = prepareQuestions({ mode: input.mode, question: '', answer: '', questions: draftQuestions }, text);
  if ('issue' in bank) return bank;
  if (!bank.fields.question && otherIQTaskNames.length > 0) {
    return {
      issue: {
        message: text(
          `Keep at least one enabled question while another Answer check task (${otherIQTaskNames[0]}) uses the shared bank.`,
          `另有答题校验任务（${otherIQTaskNames[0]}）使用共用题库，至少需保留一道已启用题目。`
        ),
      },
    };
  }
  return {
    payload: {
      name,
      targets: input.targets.map(({ channel_id, model, credential_id }) => ({ channel_id, model, credential_id })),
      interval_minutes: intervalMinutes,
      enabled: isEdit ? input.enabled : false,
      mode: input.mode,
      weekdays: input.weekdays,
      start_hour: input.start_hour,
      end_hour: input.end_hour,
      ...bank.fields,
      ...(baseBankRevision ? { questions_revision: baseBankRevision } : {}),
    },
  };
}
