import 'package:flutter/material.dart';
import '../../brand/brand_config.dart';
import '../../core/storage/app_lock_service.dart';

class PinLockScreen extends StatefulWidget {
  final AppLockService lockService;

  const PinLockScreen({super.key, required this.lockService});

  @override
  State<PinLockScreen> createState() => _PinLockScreenState();
}

class _PinLockScreenState extends State<PinLockScreen> {
  final _ctrl = TextEditingController();
  String? _error;

  void _tryUnlock() {
    if (widget.lockService.verifyAndUnlock(_ctrl.text.trim())) {
      _ctrl.clear();
      setState(() => _error = null);
    } else {
      setState(() => _error = 'PIN 密码错误，请重试');
      _ctrl.clear();
    }
  }

  @override
  void dispose() {
    _ctrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      body: Container(
        decoration: const BoxDecoration(
          gradient: LinearGradient(
            begin: Alignment.topCenter,
            end: Alignment.bottomCenter,
            colors: [BrandConfig.gradientTop, BrandConfig.gradientBottom],
          ),
        ),
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 360),
            child: Card(
              margin: const EdgeInsets.all(24),
              child: Padding(
                padding: const EdgeInsets.all(28),
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    ClipRRect(
                      borderRadius: BorderRadius.circular(18),
                      child: Image.asset(
                        BrandConfig.logoAsset,
                        width: 68,
                        height: 68,
                      ),
                    ),
                    const SizedBox(height: 16),
                    const Text(
                      '${BrandConfig.appName} 已锁定',
                      style:
                          TextStyle(fontSize: 20, fontWeight: FontWeight.w700),
                    ),
                    const SizedBox(height: 6),
                    Text(
                      '请输入本地 PIN 密码解锁工作区',
                      style: TextStyle(
                        fontSize: 13,
                        color: Theme.of(context).colorScheme.onSurfaceVariant,
                      ),
                    ),
                    const SizedBox(height: 20),
                    TextField(
                      controller: _ctrl,
                      obscureText: true,
                      autofocus: true,
                      keyboardType: TextInputType.number,
                      maxLength: 6,
                      textAlign: TextAlign.center,
                      style: const TextStyle(fontSize: 22, letterSpacing: 10),
                      decoration: InputDecoration(
                        hintText: '••••',
                        counterText: '',
                        errorText: _error,
                      ),
                      onSubmitted: (_) => _tryUnlock(),
                    ),
                    const SizedBox(height: 16),
                    SizedBox(
                      width: double.infinity,
                      child: FilledButton.icon(
                        onPressed: _tryUnlock,
                        icon: const Icon(Icons.lock_open_rounded),
                        label: const Text('解锁进入'),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}
