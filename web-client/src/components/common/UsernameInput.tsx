import {
  memo, useCallback, useEffect, useMemo, useRef, useState,
} from '../../lib/teact/teact';
import { getActions } from '../../global';

import { TME_LINK_PREFIX } from '../../config';
import {
  isUsernameValid, MAX_USERNAME_LENGTH, MIN_UPDATE_USERNAME_LENGTH, USERNAME_REGEX,
} from '../../util/entities/username';
import { debounce } from '../../util/schedulers';

import useLang from '../../hooks/useLang';
import usePreviousDeprecated from '../../hooks/usePreviousDeprecated';

import InputText from '../ui/InputText';

type OwnProps = {
  // Checks the public link of the chat instead of the current user's username
  chatId?: string;
  currentUsername?: string;
  asLink?: boolean;
  isLoading?: boolean;
  disabled?: boolean;
  externalError?: string;
  isUsernameAvailable?: boolean;
  checkedUsername?: string;
  onChange: (value: string | false) => void;
};

function escapeRegExp(value: string) {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

const ESCAPED_TME_PREFIX = escapeRegExp(TME_LINK_PREFIX.replace(/\/+$/, ''));
const LINK_PREFIX_REGEX = new RegExp(
  `^(?:${ESCAPED_TME_PREFIX}\\/?|https?:\\/\\/(?:www\\.)?(?:t\\.me|aiwl2027\\.com)(?:\\/u)?\\/?)`,
  'i',
);
const USERNAME_LOCKED_TEXT = '用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员';

const runDebouncedForCheckUsername = debounce((cb) => cb(), 250, false);

const UsernameInput = ({
  chatId,
  currentUsername,
  asLink,
  isLoading,
  disabled,
  externalError,
  isUsernameAvailable,
  checkedUsername,
  onChange,
}: OwnProps) => {
  const { checkUsername, checkPublicLink } = getActions();
  const [username, setUsername] = useState(currentUsername || '');
  const checkSeqRef = useRef(0);

  const lang = useLang();
  const label = asLink ? lang('SetUrlPlaceholder') : lang('Username');

  const previousIsUsernameAvailable = usePreviousDeprecated(isUsernameAvailable);
  const renderingIsUsernameAvailable = currentUsername !== username
    ? (isUsernameAvailable ?? previousIsUsernameAvailable) : undefined;
  const isChecking = !disabled
    && Boolean(username)
    && isUsernameValid(username, true)
    && currentUsername !== username
    && checkedUsername !== username;

  const [usernameSuccess, usernameError] = useMemo(() => {
    if (disabled) {
      return [];
    }
    if (externalError === 'USERNAME_CHANGE_LOCKED') {
      return [undefined, USERNAME_LOCKED_TEXT];
    }
    if (!username.length) {
      return [];
    }

    if (username.length < MIN_UPDATE_USERNAME_LENGTH) {
      return [undefined, lang(asLink ? 'SetUrlShort' : 'UsernameShort')];
    }
    if (username.length > MAX_USERNAME_LENGTH) {
      return [undefined, lang(asLink ? 'SetUrlLong' : 'UsernameLong')];
    }
    if (!USERNAME_REGEX.test(username)) {
      return [undefined, lang(asLink ? 'SetUrlInvalid' : 'UsernameInvalid')];
    }

    if (renderingIsUsernameAvailable === undefined || isChecking) {
      return [];
    }

    // Variable `isUsernameAvailable` is initialized with `undefined`, so a strict false check is required
    return [
      renderingIsUsernameAvailable
        ? (asLink ? lang('SetUrlAvailable', { url: label }) : lang('UsernameAvailable', { username: label }))
        : undefined,
      renderingIsUsernameAvailable === false
        ? (externalError === 'USERNAME_INVALID'
          ? lang(asLink ? 'SetUrlInvalid' : 'UsernameInvalid')
          : (externalError && externalError !== 'USERNAME_OCCUPIED'
            ? externalError
            : lang(asLink ? 'SetUrlInUse' : 'UsernameInUse')))
        : undefined,
    ];
  }, [disabled, externalError, username, renderingIsUsernameAvailable, isChecking, lang, asLink, label]);

  useEffect(() => {
    checkSeqRef.current += 1;
    setUsername(currentUsername || '');
  }, [asLink, currentUsername]);

  const handleUsernameChange = useCallback((e: React.ChangeEvent<HTMLInputElement>) => {
    if (disabled) return;
    const value = e.target.value.trim();
    // Prevent prefix editing
    if (asLink && !LINK_PREFIX_REGEX.test(value)) {
      if (!value.length) {
        checkSeqRef.current += 1;
        setUsername('');
        onChange?.('');
      }
      return;
    }
    const newUsername = (
      asLink
        ? value.replace(LINK_PREFIX_REGEX, '').replace(LINK_PREFIX_REGEX, '')
        : value.replace(LINK_PREFIX_REGEX, '')
    ).replace(/^@/, '');

    setUsername(newUsername);

    const isValid = newUsername === '' ? true : isUsernameValid(newUsername, true);
    if (!isValid) {
      checkSeqRef.current += 1;
      onChange?.(false);
      return;
    }

    const seq = ++checkSeqRef.current;
    onChange?.(newUsername);

    if (!newUsername || newUsername === currentUsername) return;

    runDebouncedForCheckUsername(() => {
      if (checkSeqRef.current !== seq) return;
      if (newUsername === currentUsername) return;

      if (chatId) {
        checkPublicLink({ chatId, username: newUsername });
      } else {
        checkUsername({ username: newUsername });
      }
    });
  }, [disabled, asLink, chatId, checkPublicLink, checkUsername, currentUsername, onChange]);

  return (
    <InputText
      value={`${asLink ? TME_LINK_PREFIX : ''}${username}`}
      onChange={handleUsernameChange}
      label={isChecking ? lang('Checking') : label}
      error={usernameError}
      success={usernameSuccess}
      disabled={disabled}
      readOnly={isLoading || disabled}
      teactExperimentControlled
    />
  );
};

export default memo(UsernameInput);
