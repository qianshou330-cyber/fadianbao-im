// FaDianBao (发电报) v3.0: Route all Telegram Web A API calls through our private Go v3.0 REST/WebSocket adapter
export {
  initApi,
  initReadOnlyApi,
  closeApi,
  reconnectApi,
  callApi,
  cancelApiProgress,
  cancelApiProgressMaster,
  callApiLocal,
  handleMethodCallback,
  handleMethodResponse,
  updateFullLocalDb,
  updateLocalDb,
  setShouldEnableDebugLog,
} from '../fadianbao/connector';
