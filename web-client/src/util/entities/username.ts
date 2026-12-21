export const MIN_USERNAME_LENGTH = 5;
export const MIN_UPDATE_USERNAME_LENGTH = 5;
export const MAX_USERNAME_LENGTH = 32;
export const USERNAME_REGEX = /^[A-Za-z][A-Za-z0-9_]{4,31}$/;

export function isUsernameValid(username: string, isUpdating?: boolean) {
  const minUsernameLength = isUpdating ? MIN_UPDATE_USERNAME_LENGTH : MIN_USERNAME_LENGTH;
  return username.length >= minUsernameLength
    && username.length <= MAX_USERNAME_LENGTH
    && USERNAME_REGEX.test(username);
}
