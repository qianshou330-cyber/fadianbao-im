import { memo, useMemo } from '../../../lib/teact/teact';
import { getActions } from '../../../global';

import type { TabState } from '../../../global/types';

import { prepareMapUrl } from '../../../util/map';

import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';

import Button from '../../ui/Button';
import Modal, {
  ModalCloseButton,
  ModalHeader,
  ModalTitle,
} from '@gili/modal/Modal';

import styles from './MapModal.module.scss';

export type OwnProps = {
  modal: NonNullable<TabState['mapModal']>;
  isOpen: boolean;
};

const OpenMapModal = ({ modal, isOpen }: OwnProps) => {
  const { closeMapModal } = getActions();

  const { point: geoPoint, zoom } = modal;

  const lang = useLang();

  const handleClose = useLastCallback(() => {
    closeMapModal();
  });

  const [amapUrl, bingUrl, appleUrl, osmUrl] = useMemo(() => {
    const amap = prepareMapUrl('amap', geoPoint, zoom);
    const bing = prepareMapUrl('bing', geoPoint, zoom);
    const apple = prepareMapUrl('apple', geoPoint, zoom);
    const osm = prepareMapUrl('osm', geoPoint, zoom);

    return [amap, bing, apple, osm];
  }, [geoPoint, zoom]);

  const openUrl = useLastCallback((url: string) => {
    closeMapModal();
    window.open(url, '_blank', 'noopener');
  });

  const handleAmapClick = useLastCallback(() => {
    openUrl(amapUrl);
  });

  const handleBingClick = useLastCallback(() => {
    openUrl(bingUrl);
  });

  const handleAppleClick = useLastCallback(() => {
    openUrl(appleUrl);
  });

  const handleOsmClick = useLastCallback(() => {
    openUrl(osmUrl);
  });

  const header = useMemo(() => (
    <ModalHeader>
      <ModalCloseButton />
      <ModalTitle>{lang('OpenMapWith')}</ModalTitle>
    </ModalHeader>
  ), [lang]);

  return (
    <Modal
      contentClassName={styles.root}
      isOpen={isOpen}
      header={header}
      width="slim"
      height="auto"
      ariaLabel={lang('OpenMapWith')}
      onClose={handleClose}
    >
      <div className={styles.buttons}>
        <Button noForcedUpperCase fluid size="smaller" onClick={handleAmapClick}>
          高德地图
        </Button>
        <Button noForcedUpperCase fluid size="smaller" onClick={handleAppleClick}>
          Apple 地图
        </Button>
        <Button noForcedUpperCase fluid size="smaller" onClick={handleBingClick}>
          必应地图
        </Button>
        <Button noForcedUpperCase fluid size="smaller" onClick={handleOsmClick}>
          OpenStreetMap
        </Button>
      </div>
      <div className="dialog-buttons mt-2">
        <Button className="confirm-dialog-button" isText onClick={handleClose}>
          {lang('Cancel')}
        </Button>
      </div>
    </Modal>
  );
};

export default memo(OpenMapModal);
