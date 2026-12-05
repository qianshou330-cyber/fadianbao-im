import 'dart:convert';
import 'package:crypto/crypto.dart';
import 'package:flutter/foundation.dart';
import 'package:shared_preferences/shared_preferences.dart';

class AppLockService extends ChangeNotifier {
  static const _kPinHash = 'fdb_pin_hash';
  static const _kAutoLockMinutes = 'fdb_auto_lock_min';

  String? _pinHash;
  int _autoLockMinutes = 5;
  bool _isLocked = false;
  DateTime _lastActivity = DateTime.now();

  bool get isEnabled => _pinHash != null && _pinHash!.isNotEmpty;
  bool get isLocked => isEnabled && _isLocked;
  int get autoLockMinutes => _autoLockMinutes;

  Future<void> load() async {
    final prefs = await SharedPreferences.getInstance();
    _pinHash = prefs.getString(_kPinHash);
    _autoLockMinutes = prefs.getInt(_kAutoLockMinutes) ?? 5;
    _isLocked = isEnabled;
    notifyListeners();
  }

  static String hashPin(String pin) {
    return sha256.convert(utf8.encode('fadianbao_pin_salt::$pin')).toString();
  }

  Future<void> setPin(String pin, {int? autoLockMin}) async {
    final prefs = await SharedPreferences.getInstance();
    _pinHash = hashPin(pin);
    await prefs.setString(_kPinHash, _pinHash!);
    if (autoLockMin != null) {
      _autoLockMinutes = autoLockMin;
      await prefs.setInt(_kAutoLockMinutes, autoLockMin);
    }
    _isLocked = false;
    _lastActivity = DateTime.now();
    notifyListeners();
  }

  Future<void> disablePin() async {
    final prefs = await SharedPreferences.getInstance();
    await prefs.remove(_kPinHash);
    _pinHash = null;
    _isLocked = false;
    notifyListeners();
  }

  Future<void> setAutoLockMinutes(int minutes) async {
    final prefs = await SharedPreferences.getInstance();
    _autoLockMinutes = minutes;
    await prefs.setInt(_kAutoLockMinutes, minutes);
    notifyListeners();
  }

  bool verifyAndUnlock(String pin) {
    if (!isEnabled) {
      _isLocked = false;
      notifyListeners();
      return true;
    }
    if (hashPin(pin) == _pinHash) {
      _isLocked = false;
      _lastActivity = DateTime.now();
      notifyListeners();
      return true;
    }
    return false;
  }

  void lockNow() {
    if (!isEnabled) return;
    _isLocked = true;
    notifyListeners();
  }

  void recordActivity() {
    _lastActivity = DateTime.now();
  }

  void checkAutoLock() {
    if (!isEnabled || _isLocked || _autoLockMinutes <= 0) return;
    if (DateTime.now().difference(_lastActivity).inMinutes >=
        _autoLockMinutes) {
      _isLocked = true;
      notifyListeners();
    }
  }
}
